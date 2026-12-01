// lanvault: a single-binary LAN file share with automatic per-file versioning.
// Standard library only. Current files live as plain files in the shared folder;
// history, the activity feed and temporary uploads live in <shared>/.lanvault.
package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed index.html
var indexHTML []byte

const metaDir = ".lanvault"

var (
	vidRe      = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}\.[0-9]{6}$`)
	errBadPath = errors.New("非法路径")
)

// userErr is a problem the user can act on; it is reported as 409.
type userErr string

func (e userErr) Error() string { return string(e) }

var errConflict = userErr("冲突：服务器上的这个文件已被别人改过")

// Entry is one line of a file's history log (.lanvault/hist/<id>/log.jsonl)
// and of the shared activity feed (.lanvault/activity.jsonl).
// Every superseded version V is kept as the blob .lanvault/hist/<id>/<V>.
type Entry struct {
	V      string `json:"v,omitempty"`
	Path   string `json:"path"`
	Act    string `json:"act"` // upload | restore | delete | external | mkdir
	User   string `json:"user,omitempty"`
	Note   string `json:"note,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Hash   string `json:"hash,omitempty"`
	Time   int64  `json:"time"`            // unix ms
	MTime  int64  `json:"mtime,omitempty"` // on-disk mtime (ns) while this version is current
	Batch  string `json:"batch,omitempty"`
	From   string `json:"from,omitempty"`   // restore: source version
	Target string `json:"target,omitempty"` // delete: the file or folder the user deleted
}

type Store struct {
	root, meta string
	keep       int
	pass       string       // access password ("" = none)
	key        []byte       // signs short-lived download/upload links handed to agents
	upd        *updater     // nil in tests
	writing    atomic.Int32 // changes in progress, and when the last one began (unix ms):
	lastWrite  atomic.Int64 // automatic updates wait for a quiet moment
	mu         sync.Mutex   // serialises every change to the tree and the logs
	lastV      time.Time
}

var stdin = bufio.NewReader(os.Stdin)

var version = "dev" // set at release: -ldflags "-X main.version=1.0.0"

func main() {
	dir := flag.String("dir", "", "共享目录，不存在会自动创建（默认：程序所在目录下的 shared）")
	port := flag.Int("port", 0, "端口（默认 8080）")
	pass := flag.String("password", "", "访问密码，留空表示不设密码")
	keep := flag.Int("keep", 0, "每个文件最多保留的历史版本数，0 表示不限")
	local := flag.String("local", "", "管理员的本地映射目录（默认：用户目录下的 LanVault）")
	auto := flag.Bool("autoupdate", true, "每天从 GitHub 自动更新（-autoupdate=false 关闭）")
	showVersion := flag.Bool("version", false, "显示版本号后退出")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	cfg := loadConfig()
	changed := false
	flag.Visit(func(f *flag.Flag) {
		changed = true
		switch f.Name {
		case "dir":
			cfg.Dir = *dir
			if *dir != "" {
				if abs, err := filepath.Abs(*dir); err == nil {
					cfg.Dir = abs // a later double-click may start in another folder
				}
			}
		case "password":
			cfg.Password = *pass
		case "keep":
			cfg.Keep = *keep
		case "port":
			cfg.Port = *port
		case "local":
			cfg.Local = *local
		case "autoupdate":
			cfg.AutoUpdate = auto
		}
	})
	if changed {
		saveConfig(cfg)
		fmt.Printf("设置已保存到 %s，以后直接双击即按相同设置启动\n", configPath())
	}
	if cfg.Local == "" {
		cfg.Local = defaultLocal()
	}
	if runtime.GOOS == "windows" && os.Getenv("LANVAULT_BACKGROUND") == "" && os.Getenv("LANVAULT_RESTARTED") == "" &&
		interactive() && ownConsole() {
		goBackground(cfg) // double-clicked
		return
	}
	runServer(cfg)
}

// goBackground handles a double-click on Windows: the server goes on without
// a window (its output in lanvault.log next to the program) and the admin page
// opens. If it already runs, the page just opens.
func goBackground(cfg Config) {
	setConsoleVisible(false)
	port := portOr(cfg.Port, 8080)
	page := fmt.Sprintf("http://localhost:%d", port)
	if lanvaultAt(port) {
		openURL(page)
		return
	}
	logPath := filepath.Join(filepath.Dir(selfPath), "lanvault.log")
	if fi, err := os.Stat(logPath); err == nil && fi.Size() > 5<<20 {
		os.Rename(logPath, logPath+".1")
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		setConsoleVisible(true)
		fatal("无法写入日志 %s：%v", logPath, err)
	}
	cmd, err := startBackground(logFile)
	if err != nil {
		setConsoleVisible(true)
		fatal("无法在后台启动：%v", err)
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		select {
		case <-exited:
			setConsoleVisible(true)
			fatal("后台启动失败：\n%s", lastLines(logPath, 4))
		default:
		}
		if lanvaultAt(port) {
			openURL(page)
			return
		}
	}
	setConsoleVisible(true)
	fatal("后台启动超时，详见 %s", logPath)
}

// lanvaultAt reports whether LanVault already answers on this computer's port.
func lanvaultAt(port int) bool {
	resp, err := (&http.Client{Timeout: time.Second}).Get(fmt.Sprintf("http://127.0.0.1:%d/local/info", port))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized { // it has a password
		return strings.Contains(resp.Header.Get("WWW-Authenticate"), `realm="lanvault"`)
	}
	var info struct{ Version string }
	return resp.StatusCode == 200 && json.NewDecoder(resp.Body).Decode(&info) == nil && info.Version != ""
}

func lastLines(path string, n int) string {
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// apiStop stops the server (administrator only); double-clicking starts it again.
func (s *Store) apiStop(w http.ResponseWriter, r *http.Request) {
	if s.upd == nil {
		fail(w, userErr("这里不能停止服务"))
		return
	}
	writeJSON(w, 200, map[string]any{"stopping": true})
	go func() {
		time.Sleep(300 * time.Millisecond) // let the reply reach the page
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		s.upd.srv.Load().Shutdown(ctx)
		cancel()
		log.Print("服务已停止")
		os.Exit(0)
	}()
}

func portOr(p, def int) int {
	if p > 0 {
		return p
	}
	return def
}

func runServer(cfg Config) {
	port := portOr(cfg.Port, 8080)
	dir := cfg.Dir
	if dir == "" {
		dir = filepath.Join(filepath.Dir(selfPath), "shared")
	}
	restarted := os.Getenv("LANVAULT_RESTARTED") != ""                      // started by an update
	time.AfterFunc(10*time.Second, func() { os.Remove(selfPath + ".old") }) // left by a Windows update
	root, err := filepath.Abs(dir)
	if err != nil {
		fatal("%v", err)
	}
	s := &Store{root: root, meta: filepath.Join(root, metaDir), keep: cfg.Keep}
	tmp := filepath.Join(s.meta, "tmp")
	os.RemoveAll(tmp) // leftovers from interrupted uploads
	for _, d := range []string{root, filepath.Join(s.meta, "hist"), tmp} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			fatal("无法创建目录 %s：%v", d, err)
		}
	}
	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	for i := 0; err != nil && restarted && i < 60; i++ { // the old program may still be letting go of the port
		time.Sleep(250 * time.Millisecond)
		ln, err = net.Listen("tcp", fmt.Sprintf(":%d", port))
	}
	if err != nil {
		fatal("端口 %d 无法使用（可能已被占用），可用 -port 换一个：%v", port, err)
	}

	// The administrator's local-mapping tool, reachable only from this computer.
	admin := &Client{server: fmt.Sprintf("http://127.0.0.1:%d", port), hc: &http.Client{}, share: root}
	for _, ip := range lanIPs() {
		admin.urls = append(admin.urls, fmt.Sprintf("http://%s:%d", ip, port))
	}
	if cfg.Password != "" {
		admin.auth = "Basic " + base64.StdEncoding.EncodeToString([]byte("admin:"+cfg.Password))
	}
	if err := admin.setLocal(cfg.Local); err != nil {
		log.Printf("本地映射目录 %s 不可用：%v（可在管理页面点「更改」）", cfg.Local, err)
	}

	fmt.Printf("LanVault %s 已启动，共享目录：%s\n", version, root)
	fmt.Println("同事在浏览器中打开下面任一地址即可使用，无需安装：")
	for _, ip := range lanIPs() {
		fmt.Printf("  http://%s:%d\n", ip, port)
	}
	adminURL := fmt.Sprintf("http://localhost:%d", port)
	fmt.Printf("管理员在本机打开：%s\n  可把文件夹直接下载/上传到本地映射目录（不打包）：%s\n", adminURL, admin.local)
	host := "localhost"
	if ips := lanIPs(); len(ips) > 0 {
		host = ips[0]
	}
	fmt.Printf("AI 智能体（如 Claude Code）一条命令连接：claude mcp add --transport http lanvault http://%s:%d/mcp\n", host, port)
	if cfg.Password != "" {
		fmt.Println("已启用密码：浏览器弹窗里用户名随意填，密码为设置的密码")
	}
	if os.Getenv("LANVAULT_BACKGROUND") != "" {
		fmt.Println("在后台运行（没有窗口）；停止服务：管理页面底部「停止服务」")
	} else {
		fmt.Println("关闭此窗口或按 Ctrl+C 即停止服务")
	}
	if interactive() && !restarted { // double-clicked: open the admin page
		openURL(adminURL)
	}

	s.upd = &updater{s: s, port: port}
	s.upd.auto.Store(cfg.AutoUpdate == nil || *cfg.AutoUpdate)
	srv := &http.Server{Handler: s.routes(cfg.Password, admin), ReadHeaderTimeout: 20 * time.Second}
	s.upd.srv.Store(srv)
	go s.upd.loop()
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		fatal("%v", err)
	}
	select {} // an update is restarting the program
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	if runtime.GOOS == "windows" { // keep a double-clicked console window open
		fmt.Fprint(os.Stderr, "按回车键退出…")
		stdin.ReadString('\n')
	}
	os.Exit(1)
}

func serveIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(indexHTML)
}

// lanIPs lists this computer's IPv4 addresses, the usual office LAN ranges
// first (192.168/16, then 10/8, then 172.16/12), so virtual adapters sink.
func lanIPs() []string {
	var out []net.IP
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip := n.IP.To4(); ip != nil && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
				out = append(out, ip)
			}
		}
	}
	rank := func(ip net.IP) int {
		switch {
		case ip[0] == 192 && ip[1] == 168:
			return 0
		case ip[0] == 10:
			return 1
		case ip[0] == 172 && ip[1]&0xf0 == 16:
			return 2
		}
		return 3
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i]) < rank(out[j]) })
	s := make([]string, len(out))
	for i, ip := range out {
		s[i] = ip.String()
	}
	return s
}

func init() {
	for ext, t := range map[string]string{
		".txt": "text/plain; charset=utf-8", ".md": "text/plain; charset=utf-8",
		".log": "text/plain; charset=utf-8", ".csv": "text/plain; charset=utf-8",
		".pdf": "application/pdf", ".mp4": "video/mp4", ".mp3": "audio/mpeg",
	} {
		mime.AddExtensionType(ext, t)
	}
}

// ---------- HTTP ----------

func (s *Store) routes(pass string, admin *Client) http.Handler {
	s.pass = pass
	if s.key == nil {
		s.key = make([]byte, 32)
		rand.Read(s.key)
	}
	m := http.NewServeMux()
	admin.mount(m)
	m.HandleFunc("POST /mcp", s.handleMCP)
	m.Handle("GET /local/update", thisComputerOnly(s.apiUpdateStatus))
	m.Handle("POST /local/update", thisComputerOnly(s.apiUpdate))
	m.Handle("POST /local/stop", thisComputerOnly(s.apiStop))
	m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { // no server-initiated stream
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	})
	m.HandleFunc("GET /{$}", serveIndex)
	m.HandleFunc("GET /f/{path...}", s.serveFile)
	m.HandleFunc("GET /api/list", s.apiList)
	m.HandleFunc("GET /api/tree", s.apiTree)
	m.HandleFunc("GET /api/notice", s.apiNotice)
	m.HandleFunc("POST /api/notice", s.apiSetNotice)
	m.HandleFunc("GET /api/history", s.apiHistory)
	m.HandleFunc("GET /api/version", s.apiVersion)
	m.HandleFunc("GET /api/zip", s.apiZip)
	m.HandleFunc("GET /api/activity", s.apiActivity)
	m.HandleFunc("GET /api/trash", s.apiTrash)
	m.HandleFunc("PUT /api/upload", s.apiUpload)
	m.HandleFunc("POST /api/mkdir", s.apiMkdir)
	m.HandleFunc("POST /api/delete", s.apiDelete)
	m.HandleFunc("POST /api/restore", s.apiRestore)
	m.HandleFunc("POST /api/undelete", s.apiUndelete)
	m.HandleFunc("POST /api/purge", s.apiPurge)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pass != "" {
			_, p, ok := r.BasicAuth()
			if (!ok || subtle.ConstantTimeCompare([]byte(p), []byte(pass)) != 1) && !s.signedOK(r) {
				w.Header().Set("WWW-Authenticate", `Basic realm="lanvault", charset="UTF-8"`)
				http.Error(w, "需要密码", http.StatusUnauthorized)
				return
			}
		}
		// Changes must come from our page: a custom header cannot be sent cross-site
		// without CORS. /mcp guards itself (JSON body and Origin check).
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if r.URL.Path != "/mcp" && r.Header.Get("X-Lanvault") == "" {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			s.writing.Add(1)
			s.lastWrite.Store(nowMs())
			defer s.writing.Add(-1)
		}
		m.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, err error) {
	code, msg := http.StatusInternalServerError, err.Error()
	var ue userErr
	switch {
	case errors.Is(err, errBadPath):
		code = http.StatusBadRequest
	case errors.As(err, &ue):
		code = http.StatusConflict
	case errors.Is(err, fs.ErrNotExist):
		code, msg = http.StatusNotFound, "文件或文件夹不存在"
	}
	writeJSON(w, code, map[string]string{"error": msg})
}

func cleanRel(p string) (string, error) {
	p = strings.Trim(path.Clean("/"+strings.ReplaceAll(p, "\\", "/")), "/")
	if p == "" {
		return "", nil
	}
	for _, c := range strings.Split(p, "/") {
		if strings.EqualFold(c, metaDir) || strings.ContainsFunc(c, func(r rune) bool { return r < 0x20 }) {
			return "", errBadPath
		}
		if runtime.GOOS == "windows" && (strings.ContainsAny(c, `<>:"|?*`) || strings.HasSuffix(c, ".") || strings.HasSuffix(c, " ")) {
			return "", errBadPath
		}
	}
	return p, nil
}

func limit(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// meta extracts who/why/batch from the query; the user falls back to the client IP.
func meta(r *http.Request) Entry {
	q := r.URL.Query()
	e := Entry{User: limit(q.Get("user"), 40), Note: limit(q.Get("note"), 500), Batch: limit(q.Get("batch"), 40)}
	if e.User == "" {
		e.User, _, _ = net.SplitHostPort(r.RemoteAddr)
	}
	return e
}

func attachment(name string) string {
	if v := mime.FormatMediaType("attachment", map[string]string{"filename": name}); v != "" {
		return v
	}
	return "attachment"
}

func activeType(ct string) bool { // types that could run script in our origin
	ct = strings.ToLower(ct)
	for _, p := range []string{"text/html", "application/xhtml", "image/svg", "text/xml", "application/xml", "javascript"} {
		if strings.Contains(ct, p) {
			return true
		}
	}
	return false
}

func (s *Store) serveFile(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.PathValue("path"))
	if err != nil || rel == "" {
		http.NotFound(w, r)
		return
	}
	f, err := openRead(s.abs(rel))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}
	ct := mime.TypeByExtension(strings.ToLower(path.Ext(rel)))
	dl := r.URL.Query().Has("dl")
	if ct == "" || activeType(ct) {
		ct, dl = "application/octet-stream", true
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if dl {
		w.Header().Set("Content-Disposition", attachment(fi.Name()))
	}
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

type item struct {
	Name  string `json:"name"`
	Dir   bool   `json:"dir,omitempty"`
	Size  int64  `json:"size,omitempty"`
	MTime int64  `json:"mtime"`
	User  string `json:"user,omitempty"`
	Note  string `json:"note,omitempty"`
	Vers  int    `json:"vers,omitempty"`
}

func (s *Store) apiList(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	out, err := s.listDir(rel)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"path": rel, "entries": out})
}

// describe summarises one entry; for a file: its current version number and
// that version's author and note.
func (s *Store) describe(rel string, info fs.FileInfo) item {
	it := item{Name: path.Base(rel), Dir: info.IsDir(), MTime: info.ModTime().UnixMilli()}
	if it.Dir {
		return it
	}
	it.Size = info.Size()
	ents, _ := readLog(s.histDir(rel))
	for _, e := range ents {
		if e.Act != "delete" {
			it.Vers++
		}
	}
	if l, ok := last(ents); ok && matches(l, info) {
		it.User, it.Note = l.User, l.Note
	} else {
		it.Vers++ // placed or edited directly on the server, not yet recorded
	}
	return it
}

// listDir describes one folder: folders first, then files with their latest
// version's author and note.
func (s *Store) listDir(rel string) ([]item, error) {
	ds, err := os.ReadDir(s.abs(rel))
	if err != nil {
		return nil, err
	}
	out := []item{}
	for _, d := range ds {
		if d.Name() == metaDir {
			continue
		}
		info, err := os.Stat(filepath.Join(s.abs(rel), d.Name())) // follows symlinks
		if err != nil {
			continue
		}
		out = append(out, s.describe(path.Join(rel, d.Name()), info))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

type treeFile struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // unix ms
	Hash  string `json:"hash"`
}

// apiTree lists every file (with its content hash) and folder under path,
// for clients that mirror the share into a local folder.
func (s *Store) apiTree(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	out := struct {
		Files []treeFile `json:"files"`
		Dirs  []string   `json:"dirs"`
	}{[]treeFile{}, []string{}}
	add := func(r string, fi fs.FileInfo) {
		if h, err := s.current(r, fi); err == nil {
			out.Files = append(out.Files, treeFile{r, h.Size, fi.ModTime().UnixMilli(), h.Hash})
		}
	}
	base := s.abs(rel)
	fi, err := os.Stat(base)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		fail(w, err)
		return
	case !fi.IsDir():
		add(rel, fi)
	default:
		filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			sub, _ := filepath.Rel(s.root, p)
			sub = filepath.ToSlash(sub)
			if d.IsDir() {
				if d.Name() == metaDir {
					return filepath.SkipDir
				}
				if sub != "." {
					out.Dirs = append(out.Dirs, sub)
				}
				return nil
			}
			if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
				add(sub, info)
			}
			return nil
		})
	}
	writeJSON(w, 200, out)
}

func (s *Store) apiHistory(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		fail(w, errBadPath)
		return
	}
	dir := s.histDir(rel)
	s.mu.Lock()
	cur := ""
	if fi, err := os.Stat(s.abs(rel)); err == nil && !fi.IsDir() {
		if h, err := s.head(rel, fi); err == nil {
			cur = h.V
		}
	}
	ents, err := readLog(dir)
	s.mu.Unlock()
	if err != nil {
		fail(w, err)
		return
	}
	type ver struct {
		Entry
		Current bool `json:"current,omitempty"`
		Avail   bool `json:"avail,omitempty"`
	}
	out := []ver{}
	for i := len(ents) - 1; i >= 0; i-- {
		v := ver{Entry: ents[i], Current: ents[i].V != "" && ents[i].V == cur}
		if v.Act != "delete" && !v.Current {
			_, err := os.Stat(filepath.Join(dir, v.V))
			v.Avail = err == nil
		}
		out = append(out, v)
	}
	writeJSON(w, 200, map[string]any{"path": rel, "versions": out})
}

func (s *Store) apiVersion(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel, err := cleanRel(q.Get("path"))
	vid := q.Get("v")
	if err != nil || rel == "" || !vidRe.MatchString(vid) {
		fail(w, errBadPath)
		return
	}
	f, err := openRead(filepath.Join(s.histDir(rel), vid))
	if err != nil {
		fail(w, userErr("该版本不存在或已被清理"))
		return
	}
	defer f.Close()
	fi, _ := f.Stat()
	base := path.Base(rel)
	ext := path.Ext(base)
	name := strings.TrimSuffix(base, ext) + "_" + vid[:15] + ext
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", attachment(name))
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

var storedExt = map[string]bool{ // already compressed: store, don't deflate
	".zip": true, ".7z": true, ".rar": true, ".gz": true, ".xz": true, ".bz2": true,
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".heic": true,
	".mp4": true, ".mov": true, ".mkv": true, ".avi": true, ".mp3": true, ".m4a": true,
	".docx": true, ".xlsx": true, ".pptx": true,
}

func (s *Store) apiZip(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	base := s.abs(rel)
	if fi, err := os.Stat(base); err != nil || !fi.IsDir() {
		fail(w, fs.ErrNotExist)
		return
	}
	name := path.Base(rel)
	if rel == "" {
		name = filepath.Base(s.root)
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", attachment(name+".zip"))
	zw := zip.NewWriter(w)
	defer zw.Close()
	filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // skip unreadable entries
		}
		if d.IsDir() && d.Name() == metaDir {
			return filepath.SkipDir
		}
		sub, _ := filepath.Rel(base, p)
		zname := path.Join(name, filepath.ToSlash(sub))
		if d.IsDir() {
			if sub != "." {
				zw.Create(zname + "/")
			}
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		hdr, _ := zip.FileInfoHeader(info)
		hdr.Name, hdr.Method = zname, zip.Deflate
		if storedExt[strings.ToLower(filepath.Ext(p))] {
			hdr.Method = zip.Store
		}
		fw, err := zw.CreateHeader(hdr)
		if err != nil {
			return err // client went away
		}
		f, err := openRead(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		_, err = io.Copy(fw, f)
		return err
	})
}

func (s *Store) apiActivity(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"items": s.recent(3000)})
}

func (s *Store) apiTrash(w http.ResponseWriter, r *http.Request) {
	groups := s.trash()
	files, bytes := 0, int64(0)
	for _, g := range groups {
		files += len(g.Files)
		bytes += g.Bytes
	}
	writeJSON(w, 200, map[string]any{"groups": groups, "files": files, "bytes": bytes, "canPurge": thisComputer(r)})
}

// apiPurge permanently removes deleted files, with all their old versions,
// from the trash: one file (path), one delete action (batch) or everything
// (all=1). It cannot be undone, so only the administrator may do it.
func (s *Store) apiPurge(w http.ResponseWriter, r *http.Request) {
	if !thisComputer(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "只有管理员（在服务器本机打开的页面）可以彻底删除"})
		return
	}
	q := r.URL.Query()
	var paths []string
	if q.Get("path") != "" {
		rel, err := cleanRel(q.Get("path"))
		if err != nil || rel == "" {
			fail(w, errBadPath)
			return
		}
		paths = []string{rel}
	} else if q.Get("batch") != "" || q.Get("all") == "1" {
		for _, g := range s.trash() {
			if q.Get("all") == "1" || g.Batch == q.Get("batch") {
				for _, f := range g.Files {
					paths = append(paths, f.Path)
				}
			}
		}
	}
	user, batch := meta(r).User, fmt.Sprintf("x%d", time.Now().UnixNano())
	n, freed := 0, int64(0)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rel := range paths {
		dir := s.histDir(rel)
		ents, _ := readLog(dir)
		if l, ok := last(ents); !ok || l.Act != "delete" {
			continue // restored or re-uploaded in the meantime
		}
		if _, err := os.Lstat(s.abs(rel)); err == nil {
			continue
		}
		size := dirSize(dir)
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("彻底删除 %s 失败：%v", rel, err)
			continue
		}
		n++
		freed += size
		s.feed(Entry{Path: rel, Act: "purge", User: user, Size: size, Time: nowMs(), Batch: batch})
	}
	if n == 0 {
		fail(w, userErr("回收站里没有这些文件（可能已被恢复或清理）"))
		return
	}
	writeJSON(w, 200, map[string]any{"purged": n, "freed": freed})
}

func dirSize(dir string) int64 {
	var n int64
	ds, _ := os.ReadDir(dir)
	for _, d := range ds {
		if fi, err := d.Info(); err == nil && !fi.IsDir() {
			n += fi.Size()
		}
	}
	return n
}

// notice is the administrator's rules text shown prominently to everyone
// (.lanvault/notice.json).
type notice struct {
	Text string `json:"text"`
	User string `json:"user,omitempty"`
	Time int64  `json:"time,omitempty"` // unix ms of the last change
}

func (s *Store) notice() notice {
	var n notice
	if b, err := os.ReadFile(filepath.Join(s.meta, "notice.json")); err == nil {
		json.Unmarshal(b, &n)
	}
	return n
}

func (s *Store) apiNotice(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.notice())
}

// apiSetNotice replaces the rules text; only the administrator, i.e. a page
// opened on the server machine itself, may change it.
func (s *Store) apiSetNotice(w http.ResponseWriter, r *http.Request) {
	if !thisComputer(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "只有管理员（在服务器本机打开的页面）可以修改文件管理规范"})
		return
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		fail(w, err)
		return
	}
	n := notice{Text: strings.TrimSpace(strings.ReplaceAll(string(b), "\r\n", "\n")), User: meta(r).User, Time: nowMs()}
	data, _ := json.Marshal(n)
	s.mu.Lock()
	defer s.mu.Unlock()
	file := filepath.Join(s.meta, "notice.json")
	if err := os.WriteFile(file+".tmp", data, 0o644); err != nil {
		fail(w, err)
		return
	}
	if err := os.Rename(file+".tmp", file); err != nil {
		fail(w, err)
		return
	}
	s.feed(Entry{Act: "notice", User: n.User, Time: n.Time})
	writeJSON(w, 200, n)
}

func (s *Store) apiUpload(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		fail(w, errBadPath)
		return
	}
	tmp, sum, err := s.spool(r.Body)
	if err != nil {
		fail(w, fmt.Errorf("上传中断：%v", err))
		return
	}
	e := meta(r)
	e.Act, e.Hash = "upload", sum
	var base *string // expected current content hash; "" = must not exist yet
	if r.URL.Query().Has("base") {
		b := r.URL.Query().Get("base")
		base = &b
	}
	changed, err := s.commit(rel, tmp, e, base)
	if err != nil {
		os.Remove(tmp)
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"changed": changed})
}

func (s *Store) apiMkdir(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		fail(w, errBadPath)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	abs := s.abs(rel)
	if fi, err := os.Stat(abs); err == nil {
		if !fi.IsDir() {
			fail(w, userErr("已存在同名文件"))
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		fail(w, userErr("无法创建文件夹（路径中有同名文件？）"))
		return
	}
	e := meta(r)
	e.Act, e.Path, e.Time = "mkdir", rel+"/", nowMs()
	s.feed(e)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Store) apiDelete(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		fail(w, errBadPath)
		return
	}
	n, err := s.remove(rel, meta(r).User)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": n})
}

func (s *Store) apiRestore(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel, err := cleanRel(q.Get("path"))
	if err != nil || rel == "" {
		fail(w, errBadPath)
		return
	}
	e := meta(r)
	if e.Note == "" {
		e.Note = "恢复到版本 " + q.Get("v")
	}
	changed, err := s.restore(rel, q.Get("v"), e)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"changed": changed})
}

func (s *Store) apiUndelete(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var paths []string
	if q.Get("path") != "" {
		rel, err := cleanRel(q.Get("path"))
		if err != nil || rel == "" {
			fail(w, errBadPath)
			return
		}
		paths = []string{rel}
	} else {
		for _, g := range s.trash() {
			if g.Batch == q.Get("batch") {
				for _, f := range g.Files {
					paths = append(paths, f.Path)
				}
			}
		}
	}
	if len(paths) == 0 {
		fail(w, fs.ErrNotExist)
		return
	}
	e := meta(r)
	e.Note, e.Batch = "从回收站恢复", fmt.Sprintf("u%d", time.Now().UnixNano())
	n, errs := 0, []string{}
	for _, p := range paths {
		if _, err := s.undelete(p, e); err != nil {
			errs = append(errs, p+"："+err.Error())
		} else {
			n++
		}
	}
	writeJSON(w, 200, map[string]any{"restored": n, "errors": errs})
}

// ---------- storage ----------

func nowMs() int64 { return time.Now().UnixMilli() }

func (s *Store) abs(rel string) string { return filepath.Join(s.root, filepath.FromSlash(rel)) }

func (s *Store) histDir(rel string) string {
	key := rel
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" { // case-insensitive file systems
		key = strings.ToLower(key)
	}
	sum := sha1.Sum([]byte(key))
	return filepath.Join(s.meta, "hist", hex.EncodeToString(sum[:10]))
}

// newVid returns a strictly increasing version id. Callers hold s.mu.
func (s *Store) newVid() string {
	t := time.Now()
	if !t.After(s.lastV) {
		t = s.lastV.Add(time.Microsecond)
	}
	s.lastV = t
	return t.Format("20060102-150405.000000")
}

func readLog(dir string) ([]Entry, error) {
	f, err := os.Open(filepath.Join(dir, "log.jsonl"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Entry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		var e Entry
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

func last(ents []Entry) (Entry, bool) {
	if len(ents) == 0 {
		return Entry{}, false
	}
	return ents[len(ents)-1], true
}

func appendLine(file string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// record appends e to rel's history log and, unless it is bookkeeping, to the
// activity feed. Callers hold s.mu.
func (s *Store) record(rel string, e Entry) error {
	dir := s.histDir(rel)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := appendLine(filepath.Join(dir, "log.jsonl"), e); err != nil {
		return err
	}
	if e.Act != "external" {
		s.feed(e)
	}
	return nil
}

var actName = map[string]string{"upload": "上传", "restore": "恢复", "delete": "删除", "mkdir": "新建文件夹", "notice": "更新了文件管理规范", "purge": "彻底删除"}

func (s *Store) feed(e Entry) {
	e.Hash, e.MTime, e.V = "", 0, ""
	if err := appendLine(filepath.Join(s.meta, "activity.jsonl"), e); err != nil {
		log.Print(err)
	}
	log.Printf("%s %s %s", e.User, actName[e.Act], e.Path)
}

func hashFile(p string) (string, error) {
	f, err := openRead(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// spool streams src into a temp file on the same volume and returns its path and sha256.
func (s *Store) spool(src io.Reader) (string, string, error) {
	f, err := os.CreateTemp(filepath.Join(s.meta, "tmp"), "up-*")
	if err != nil {
		return "", "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), src)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", "", err
	}
	return f.Name(), hex.EncodeToString(h.Sum(nil)), nil
}

// head returns the log entry describing the file now on disk. If the file was
// put there or edited outside lanvault, it first records it as an "external"
// version so that its content is not lost when archived. Callers hold s.mu.
func (s *Store) head(rel string, fi fs.FileInfo) (Entry, error) {
	ents, err := readLog(s.histDir(rel))
	if err != nil {
		return Entry{}, err
	}
	if l, ok := last(ents); ok && matches(l, fi) {
		return l, nil
	}
	sum, err := hashFile(s.abs(rel))
	if err != nil {
		return Entry{}, err
	}
	e := Entry{V: s.newVid(), Path: rel, Act: "external", Note: "在服务器上直接放入或修改",
		Size: fi.Size(), Hash: sum, Time: fi.ModTime().UnixMilli(), MTime: fi.ModTime().UnixNano()}
	return e, s.record(rel, e)
}

// matches reports whether e describes the file now on disk.
func matches(e Entry, fi fs.FileInfo) bool {
	return e.Act != "delete" && e.Size == fi.Size() && e.MTime == fi.ModTime().UnixNano()
}

// current is head without the lock when the log is already up to date.
func (s *Store) current(rel string, fi fs.FileInfo) (Entry, error) {
	if ents, err := readLog(s.histDir(rel)); err == nil {
		if l, ok := last(ents); ok && matches(l, fi) {
			return l, nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	fi, err := os.Stat(s.abs(rel))
	if err != nil {
		return Entry{}, err
	}
	return s.head(rel, fi)
}

func busy(err error) error {
	log.Printf("文件被占用：%v", err)
	return userErr("文件正被占用（可能正在服务器上被打开），请稍后重试")
}

// commit makes tmp the current content of rel and archives the previous content
// as a version. It reports false, and discards tmp, if nothing changed.
func (s *Store) commit(rel, tmp string, e Entry, base *string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dst := s.abs(rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, userErr("无法创建上级文件夹（路径中有同名文件？）")
	}
	archived := ""
	if fi, err := os.Stat(dst); err == nil {
		if fi.IsDir() {
			return false, userErr("已存在同名文件夹")
		}
		h, err := s.head(rel, fi)
		if err != nil {
			return false, err
		}
		if h.Hash == e.Hash {
			os.Remove(tmp)
			return false, nil
		}
		if base != nil && *base != h.Hash {
			return false, errConflict
		}
		archived = filepath.Join(s.histDir(rel), h.V)
		if err := os.Rename(dst, archived); err != nil {
			return false, busy(err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	} else if base != nil && *base != "" {
		return false, errConflict
	}
	if err := os.Rename(tmp, dst); err != nil {
		if archived != "" {
			os.Rename(archived, dst)
		}
		return false, err
	}
	fi, err := os.Stat(dst)
	if err != nil {
		return true, err
	}
	e.V, e.Path, e.Time, e.Size, e.MTime = s.newVid(), rel, nowMs(), fi.Size(), fi.ModTime().UnixNano()
	if err := s.record(rel, e); err != nil {
		return true, err
	}
	s.prune(rel)
	return true, nil
}

// remove moves a file, or every file under a folder, into history and records
// the deletion so it can be restored from the trash.
func (s *Store) remove(rel, user string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	abs := s.abs(rel)
	fi, err := os.Lstat(abs)
	if err != nil {
		return 0, err
	}
	batch := "d" + s.newVid()
	del := func(r string, fi fs.FileInfo) error {
		h, err := s.head(r, fi)
		if err != nil {
			return err
		}
		if err := os.Rename(s.abs(r), filepath.Join(s.histDir(r), h.V)); err != nil {
			return busy(err)
		}
		e := Entry{V: s.newVid(), Path: r, Act: "delete", User: user, Size: h.Size, Time: nowMs(), Batch: batch, Target: rel}
		if err := s.record(r, e); err != nil {
			return err
		}
		s.prune(r)
		return nil
	}
	if !fi.IsDir() {
		return 1, del(rel, fi)
	}
	var dirs []string
	n := 0
	err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		r, _ := filepath.Rel(s.root, p)
		if err := del(filepath.ToSlash(r), info); err != nil {
			return fmt.Errorf("%s：%w", filepath.ToSlash(r), err)
		}
		n++
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		os.Remove(dirs[i]) // only succeeds once empty, so a partial failure loses nothing
	}
	if err == nil && n == 0 {
		s.feed(Entry{Path: rel + "/", Act: "delete", User: user, Time: nowMs(), Batch: batch})
	}
	return n, err
}

// prune keeps at most s.keep stored old versions of rel.
func (s *Store) prune(rel string) {
	if s.keep <= 0 {
		return
	}
	dir := s.histDir(rel)
	ents, _ := readLog(dir)
	var blobs []string
	for _, e := range ents {
		if e.V != "" {
			if _, err := os.Stat(filepath.Join(dir, e.V)); err == nil {
				blobs = append(blobs, e.V)
			}
		}
	}
	for i := 0; i < len(blobs)-s.keep; i++ {
		os.Remove(filepath.Join(dir, blobs[i]))
	}
}

func (s *Store) restore(rel, vid string, e Entry) (bool, error) {
	if !vidRe.MatchString(vid) {
		return false, errBadPath
	}
	f, err := openRead(filepath.Join(s.histDir(rel), vid))
	if err != nil {
		return false, userErr("该版本不存在或已被清理")
	}
	tmp, sum, err := s.spool(f)
	f.Close()
	if err != nil {
		return false, err
	}
	e.Act, e.Hash, e.From = "restore", sum, vid
	changed, err := s.commit(rel, tmp, e, nil)
	if err != nil {
		os.Remove(tmp)
	}
	return changed, err
}

func (s *Store) undelete(rel string, e Entry) (bool, error) {
	dir := s.histDir(rel)
	ents, err := readLog(dir)
	if err != nil {
		return false, err
	}
	for i := len(ents) - 1; i >= 0; i-- {
		if ents[i].Act == "delete" || ents[i].V == "" {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, ents[i].V)); err == nil {
			return s.restore(rel, ents[i].V, e)
		}
	}
	return false, userErr("没有可恢复的版本")
}

type trashFile struct {
	Path  string `json:"path"`
	Size  int64  `json:"size"`
	Bytes int64  `json:"bytes"` // disk used, including all old versions
}

type trashGroup struct {
	Batch  string      `json:"batch"`
	Target string      `json:"target"`
	User   string      `json:"user"`
	Time   int64       `json:"time"`
	Bytes  int64       `json:"bytes"`
	Files  []trashFile `json:"files"`
}

// trash lists files whose latest event is a deletion, grouped by delete action.
func (s *Store) trash() []*trashGroup {
	root := filepath.Join(s.meta, "hist")
	ds, _ := os.ReadDir(root)
	byBatch := map[string]*trashGroup{}
	for _, d := range ds {
		ents, _ := readLog(filepath.Join(root, d.Name()))
		l, ok := last(ents)
		if !ok || l.Act != "delete" {
			continue
		}
		if _, err := os.Lstat(s.abs(l.Path)); err == nil {
			continue // something new now lives at that path
		}
		g := byBatch[l.Batch]
		if g == nil {
			g = &trashGroup{Batch: l.Batch, Target: l.Target, User: l.User, Time: l.Time}
			byBatch[l.Batch] = g
		}
		f := trashFile{l.Path, l.Size, dirSize(filepath.Join(root, d.Name()))}
		g.Files = append(g.Files, f)
		g.Bytes += f.Bytes
	}
	out := []*trashGroup{}
	for _, g := range byBatch {
		sort.Slice(g.Files, func(i, j int) bool { return g.Files[i].Path < g.Files[j].Path })
		out = append(out, g)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time > out[j].Time })
	return out
}

// recent returns up to n activity entries, newest first, from the feed's tail.
func (s *Store) recent(n int) []Entry {
	out := []Entry{}
	f, err := os.Open(filepath.Join(s.meta, "activity.jsonl"))
	if err != nil {
		return out
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return out
	}
	off := max(0, fi.Size()-2<<20)
	f.Seek(off, io.SeekStart)
	b, _ := io.ReadAll(f)
	lines := bytes.Split(b, []byte{'\n'})
	if off > 0 && len(lines) > 0 {
		lines = lines[1:] // partial line
	}
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		var e Entry
		if json.Unmarshal(lines[i], &e) == nil && e.Act != "" {
			out = append(out, e)
		}
	}
	return out
}
