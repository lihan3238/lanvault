// The administrator's local mapping: on the server machine (http://localhost)
// it copies folders between the share and a fixed local folder file by file —
// no archives — and detects conflicts. It talks to its own server over
// loopback, so every change follows the same versioning rules as the web page.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// ---------- settings ----------

// Config is lanvault.json next to the program. Options given on the command
// line are saved here, so a later plain double-click starts the same way.
type Config struct {
	Dir        string `json:"dir,omitempty"`
	Port       int    `json:"port,omitempty"`
	Password   string `json:"password,omitempty"`
	Keep       int    `json:"keep,omitempty"`
	Local      string `json:"local,omitempty"`      // the administrator's local mapping folder
	AutoUpdate *bool  `json:"autoUpdate,omitempty"` // nil = on
}

func configPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "lanvault.json"
	}
	return filepath.Join(filepath.Dir(exe), "lanvault.json")
}

func loadConfig() Config {
	var c Config
	if b, err := os.ReadFile(configPath()); err == nil {
		json.Unmarshal(b, &c)
	}
	return c
}

func saveConfig(c Config) {
	b, _ := json.MarshalIndent(c, "", "  ")
	if err := os.WriteFile(configPath(), b, 0o600); err != nil {
		log.Printf("无法保存设置到 %s：%v", configPath(), err)
	}
}

// defaultLocal is ~/LanVault: ASCII, so scripts, zip tools and backup software handle it.
func defaultLocal() string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, "LanVault")
}

func interactive() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}

// ---------- local mapping ----------

type Client struct {
	server string // this server, over loopback
	auth   string // Authorization header when the server has a password
	hc     *http.Client
	share  string     // the server's shared folder, which the mapping must not overlap
	mu     sync.Mutex // one operation at a time; guards local and its state file
	local  string
	urls   []string // addresses colleagues use, shown on the admin page
}

func (c *Client) mount(m *http.ServeMux) {
	m.HandleFunc("GET /local/info", c.apiInfo) // answers everyone, so the page can tell who it is for
	m.Handle("GET /local/status", thisComputerOnly(c.apiStatus))
	m.Handle("POST /local/pull", thisComputerOnly(c.apiSync))
	m.Handle("POST /local/push", thisComputerOnly(c.apiSync))
	m.Handle("POST /local/resolve", thisComputerOnly(c.apiResolve))
	m.Handle("POST /local/open", thisComputerOnly(c.apiOpen))
	m.Handle("POST /local/config", thisComputerOnly(c.apiConfig))
	m.Handle("GET /local/dirs", thisComputerOnly(c.apiDirs))
	m.Handle("POST /local/dirs", thisComputerOnly(c.apiNewDir))
}

// thisComputer reports whether r was sent by a browser on the server machine
// itself to a loopback name (not a LAN address, and not via DNS rebinding).
// Such requests are the administrator's.
func thisComputer(r *http.Request) bool {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(h); err != nil || ip == nil || !ip.IsLoopback() {
		return false
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// thisComputerOnly hides the local-folder API from other computers, which
// just see the plain web page.
func thisComputerOnly(h http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !thisComputer(r) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "仅限在服务器本机使用"})
			return
		}
		h(w, r)
	})
}

func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// setLocal validates a new local mapping folder; it is created on first use.
func (c *Client) setLocal(p string) error {
	p = strings.Trim(strings.TrimSpace(p), `"'`)
	if !filepath.IsAbs(p) {
		return userErr("请填写完整路径，例如 D:\\LanVault")
	}
	p = filepath.Clean(p)
	if within(p, c.share) || within(c.share, p) {
		return userErr("本地映射目录不能和服务器共享目录（" + c.share + "）互相包含")
	}
	c.local = p
	return nil
}

// ensure creates the local mapping folder before something is written to it.
func (c *Client) ensure() error {
	if c.local == "" {
		return userErr("请先点「选择…」设置本地映射目录")
	}
	if err := os.MkdirAll(filepath.Join(c.local, metaDir, "tmp"), 0o755); err != nil {
		return userErr("无法创建本地映射目录 " + c.local + "：" + err.Error())
	}
	return nil
}

func (c *Client) abs(rel string) string { return filepath.Join(c.local, filepath.FromSlash(rel)) }

func normKey(rel string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.ToLower(rel)
	}
	return rel
}

func inScope(key, scope string) bool {
	return scope == "" || key == scope || strings.HasPrefix(key, scope+"/")
}

func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// call sends a request to the server; non-2xx answers become errors.
func (c *Client) call(method, p string, q url.Values, body io.Reader, size int64) (*http.Response, error) {
	u := c.server + p
	if q != nil {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequest(method, u, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = size
	}
	req.Header.Set("X-Lanvault", "1")
	if c.auth != "" {
		req.Header.Set("Authorization", c.auth)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, errors.New("连不上服务器 " + c.server)
	}
	if resp.StatusCode >= 300 {
		var j struct{ Error string }
		json.NewDecoder(resp.Body).Decode(&j)
		resp.Body.Close()
		if j.Error == "" {
			j.Error = resp.Status
		}
		return nil, errors.New(j.Error)
	}
	return resp, nil
}

// ---------- sync state ----------

// rec remembers a file's content as of the last download/upload, so we can
// tell who changed it since: us, the server, or both.
type rec struct {
	H string `json:"h"` // sha256
	S int64  `json:"s"` // local size
	M int64  `json:"m"` // local mtime (ns)
}

type state struct {
	file  string
	m     map[string]rec
	dirty bool
}

func (c *Client) loadState() *state {
	st := &state{file: filepath.Join(c.local, metaDir, "state.json"), m: map[string]rec{}}
	if b, err := os.ReadFile(st.file); err == nil {
		json.Unmarshal(b, &st.m)
	}
	return st
}

func (st *state) set(key string, r rec) { st.m[key] = r; st.dirty = true }

func (st *state) save() {
	if !st.dirty {
		return
	}
	b, _ := json.Marshal(st.m)
	tmp := st.file + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		os.Rename(tmp, st.file)
	}
	st.dirty = false
}

const (
	stSame          = "same"
	stRemoteNew     = "remote_new"     // on server, never downloaded
	stLocalDeleted  = "local_deleted"  // downloaded before, deleted locally
	stRemoteChanged = "remote_changed" // server has a newer version, local untouched
	stLocalChanged  = "local_changed"  // edited locally, server untouched
	stLocalNew      = "local_new"      // only here, never uploaded
	stRemoteDeleted = "remote_deleted" // deleted on server, local untouched
	stConflict      = "conflict"       // both sides changed
)

func needsPull(s string) bool { return s == stRemoteNew || s == stLocalDeleted || s == stRemoteChanged }
func needsPush(s string) bool { return s == stLocalNew || s == stLocalChanged }

type fstat struct {
	Path   string
	Status string
	Size   int64
	key    string
	remote *treeFile
	lhash  string
	linfo  fs.FileInfo
}

type remoteTree struct {
	Files []treeFile `json:"files"`
	Dirs  []string   `json:"dirs"`
}

func (c *Client) tree(rel string) (*remoteTree, error) {
	resp, err := c.call("GET", "/api/tree", url.Values{"path": {rel}}, nil, 0)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var t remoteTree
	return &t, json.NewDecoder(resp.Body).Decode(&t)
}

// compare classifies every file under rel on either side. Callers hold c.mu.
func (c *Client) compare(rel string, st *state) (files []*fstat, rdirs, ldirs []string, err error) {
	t, err := c.tree(rel)
	if err != nil {
		return nil, nil, nil, err
	}
	type lf struct {
		path string
		info fs.FileInfo
	}
	locals := map[string]lf{}
	if fi, err := os.Stat(c.abs(rel)); err == nil {
		if !fi.IsDir() {
			locals[normKey(rel)] = lf{rel, fi}
		} else {
			filepath.WalkDir(c.abs(rel), func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				sub, _ := filepath.Rel(c.local, p)
				sub = filepath.ToSlash(sub)
				if d.IsDir() {
					if d.Name() == metaDir {
						return filepath.SkipDir
					}
					if sub != "." {
						ldirs = append(ldirs, sub)
					}
					return nil
				}
				if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
					locals[normKey(sub)] = lf{sub, info}
				}
				return nil
			})
		}
	}
	remotes := map[string]*treeFile{}
	for i := range t.Files {
		remotes[normKey(t.Files[i].Path)] = &t.Files[i]
	}
	keys := map[string]bool{}
	for k := range remotes {
		keys[k] = true
	}
	for k := range locals {
		keys[k] = true
	}
	scope := normKey(rel)
	for k := range st.m {
		if inScope(k, scope) {
			keys[k] = true
		}
	}
	for k := range keys {
		r, rok := remotes[k]
		l, lok := locals[k]
		b, bok := st.m[k]
		if !rok && !lok {
			delete(st.m, k)
			st.dirty = true
			continue
		}
		f := &fstat{key: k, remote: r}
		if lok {
			f.Path, f.Size, f.linfo = l.path, l.info.Size(), l.info
			if bok && b.S == l.info.Size() && b.M == l.info.ModTime().UnixNano() {
				f.lhash = b.H
			} else if f.lhash, err = hashFile(c.abs(l.path)); err != nil {
				continue // unreadable right now; skip
			}
		}
		if rok {
			f.Path, f.Size = r.Path, r.Size
		}
		switch {
		case rok && lok && r.Hash == f.lhash:
			f.Status = stSame
			if !bok || b.H != f.lhash || b.S != l.info.Size() || b.M != l.info.ModTime().UnixNano() {
				st.set(k, rec{f.lhash, l.info.Size(), l.info.ModTime().UnixNano()})
			}
		case rok && !lok:
			f.Status = stRemoteNew
			if bok {
				f.Status = stLocalDeleted
			}
		case !rok && lok:
			f.Status = stLocalNew
			if bok {
				f.Status = stLocalChanged // re-creates it on the server
				if b.H == f.lhash {
					f.Status = stRemoteDeleted
				}
			}
		case bok && b.H == r.Hash:
			f.Status = stLocalChanged
		case bok && b.H == f.lhash:
			f.Status = stRemoteChanged
		default:
			f.Status = stConflict
		}
		files = append(files, f)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, t.Dirs, ldirs, nil
}

// download replaces the local copy with the server's current version.
func (c *Client) download(f *fstat, st *state) error {
	resp, err := c.call("GET", "/f/"+escapePath(f.Path), nil, nil, 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tmp, err := os.CreateTemp(filepath.Join(c.local, metaDir, "tmp"), "dl-*")
	if err != nil {
		return err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp.Name())
		return fmt.Errorf("下载中断：%v", err)
	}
	dst := c.abs(f.Path)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		os.Remove(tmp.Name())
		return userErr("无法创建本地文件夹（路径中有同名文件？）")
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		os.Remove(tmp.Name())
		return userErr("本地文件正被打开，请关闭后重试")
	}
	if f.remote != nil {
		mt := time.UnixMilli(f.remote.MTime)
		os.Chtimes(dst, mt, mt)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		return err
	}
	st.set(f.key, rec{hex.EncodeToString(h.Sum(nil)), fi.Size(), fi.ModTime().UnixNano()})
	return nil
}

// upload sends the local file as a new version, but only if the server still
// has the version we last saw (base), so nobody's newer work is overwritten.
func (c *Client) upload(f *fstat, st *state, user, note, batch string) error {
	file, err := openRead(c.abs(f.Path))
	if err != nil {
		return err
	}
	defer file.Close()
	fi, err := file.Stat()
	if err != nil {
		return err
	}
	base := ""
	if f.remote != nil {
		base = f.remote.Hash
	}
	q := url.Values{"path": {f.Path}, "user": {user}, "note": {note}, "batch": {batch}, "base": {base}}
	h := sha256.New()
	resp, err := c.call("PUT", "/api/upload", q, io.TeeReader(file, h), fi.Size())
	if err != nil {
		return err
	}
	resp.Body.Close()
	st.set(f.key, rec{hex.EncodeToString(h.Sum(nil)), fi.Size(), fi.ModTime().UnixNano()})
	return nil
}

// ---------- local API ----------

func (c *Client) apiInfo(w http.ResponseWriter, r *http.Request) {
	if !thisComputer(r) {
		writeJSON(w, 200, map[string]any{"available": false, "version": version})
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	writeJSON(w, 200, map[string]any{"available": true, "local": c.local, "version": version, "urls": c.urls})
}

func (c *Client) apiConfig(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.setLocal(r.URL.Query().Get("local")); err != nil {
		fail(w, err)
		return
	}
	cfg := loadConfig()
	cfg.Local = c.local
	saveConfig(cfg)
	writeJSON(w, 200, map[string]any{"local": c.local})
}

type statItem struct {
	Dir    bool           `json:"dir,omitempty"`
	Status string         `json:"status,omitempty"`
	Size   int64          `json:"size,omitempty"`
	Local  bool           `json:"local,omitempty"`
	Remote bool           `json:"remote,omitempty"`
	Counts map[string]int `json:"counts,omitempty"`
}

// apiStatus summarises, for each entry directly inside path, how the local
// copy relates to the server.
func (c *Client) apiStatus(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.local == "" {
		fail(w, c.ensure())
		return
	}
	st := c.loadState()
	files, rdirs, ldirs, err := c.compare(rel, st)
	st.save()
	if err != nil {
		fail(w, err)
		return
	}
	items := map[string]*statItem{}
	child := func(p string) (string, bool) { // name directly under rel, and whether p is deeper
		if rel != "" {
			p = p[len(rel)+1:]
		}
		name, _, deeper := strings.Cut(p, "/")
		return name, deeper
	}
	dir := func(name string) *statItem {
		it := items[name]
		if it == nil {
			it = &statItem{Dir: true, Counts: map[string]int{}}
			items[name] = it
		}
		return it
	}
	for _, f := range files {
		if f.Path == rel {
			continue
		}
		name, deeper := child(f.Path)
		if !deeper {
			items[name] = &statItem{Status: f.Status, Size: f.Size, Local: f.linfo != nil, Remote: f.remote != nil}
			continue
		}
		it := dir(name)
		it.Counts[f.Status]++
		it.Local = it.Local || f.linfo != nil
		it.Remote = it.Remote || f.remote != nil
	}
	for _, d := range rdirs {
		if d != rel {
			name, _ := child(d)
			dir(name).Remote = true
		}
	}
	for _, d := range ldirs {
		if d != rel {
			name, _ := child(d)
			dir(name).Local = true
		}
	}
	writeJSON(w, 200, map[string]any{"local": c.abs(rel), "items": items})
}

// apiSync handles /local/pull (server → local) and /local/push (local →
// server), streaming progress as JSON lines.
func (c *Client) apiSync(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel, err := cleanRel(q.Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	pull := strings.HasSuffix(r.URL.Path, "/pull")
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensure(); err != nil {
		fail(w, err)
		return
	}
	st := c.loadState()
	defer st.save()
	files, rdirs, ldirs, err := c.compare(rel, st)
	if err != nil {
		fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	flusher, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	emit := func(v any) {
		enc.Encode(v)
		if flusher != nil {
			flusher.Flush()
		}
	}

	// A download settles conflicts in the server's favour (the local copy is
	// backed up first); an upload never overwrites the server and skips them.
	var todo []*fstat
	sum := map[string]int{}
	conflicts, overwritten := []string{}, []string{}
	for _, f := range files {
		sum[f.Status]++
		if (pull && (needsPull(f.Status) || f.Status == stConflict)) || (!pull && needsPush(f.Status)) {
			todo = append(todo, f)
		} else if f.Status == stConflict {
			conflicts = append(conflicts, f.Path)
		}
	}
	emit(map[string]any{"total": len(todo)})
	user, note := limit(q.Get("user"), 40), limit(q.Get("note"), 500)
	batch := fmt.Sprintf("p%d", time.Now().UnixNano())
	if pull {
		for _, d := range rdirs {
			os.MkdirAll(c.abs(d), 0o755)
		}
	} else {
		have := map[string]bool{}
		for _, d := range rdirs {
			have[normKey(d)] = true
		}
		for _, d := range ldirs { // folders (including empty ones) the server lacks
			if !have[normKey(d)] {
				if resp, err := c.call("POST", "/api/mkdir", url.Values{"path": {d}, "user": {user}, "batch": {batch}}, nil, 0); err == nil {
					resp.Body.Close()
				}
			}
		}
	}
	ok := 0
	for i, f := range todo {
		emit(map[string]any{"done": i, "cur": f.Path})
		switch {
		case pull && f.Status == stConflict:
			err = c.replaceWithServer(f, st)
			if err == nil {
				overwritten = append(overwritten, f.Path)
			} else {
				conflicts = append(conflicts, f.Path)
			}
		case pull:
			err = c.download(f, st)
		default:
			err = c.upload(f, st, user, note, batch)
		}
		if err != nil {
			emit(map[string]any{"err": f.Path + "：" + err.Error()})
			continue
		}
		ok++
		if ok%50 == 0 {
			st.save()
		}
	}
	emit(map[string]any{"summary": map[string]any{
		"ok": ok, "conflicts": conflicts, "overwritten": overwritten,
		"backupDir":     filepath.Join(c.local, metaDir, "本地备份"),
		"localChanges":  sum[stLocalChanged] + sum[stLocalNew],
		"remoteChanges": sum[stRemoteChanged] + sum[stRemoteNew] + sum[stLocalDeleted],
		"remoteDeleted": sum[stRemoteDeleted],
	}})
}

// backupLocal moves the local copy of rel into .lanvault/本地备份, stamped with the time.
func (c *Client) backupLocal(rel string) (string, error) {
	ext := path.Ext(rel)
	stem := filepath.Join(c.local, metaDir, "本地备份", filepath.FromSlash(strings.TrimSuffix(rel, ext)+"."+time.Now().Format("20060102-150405")))
	backup := stem + ext
	for i := 2; ; i++ { // never overwrite an earlier backup from the same second
		if _, err := os.Lstat(backup); err != nil {
			break
		}
		backup = fmt.Sprintf("%s-%d%s", stem, i, ext)
	}
	if err := os.MkdirAll(filepath.Dir(backup), 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(c.abs(rel), backup); err != nil {
		return "", userErr("本地文件正被打开，请关闭后重试")
	}
	return backup, nil
}

// replaceWithServer settles a conflict in the server's favour: the local copy
// is backed up, then the server's version downloaded (or the backup put back).
func (c *Client) replaceWithServer(f *fstat, st *state) error {
	backup, err := c.backupLocal(f.Path)
	if err != nil {
		return err
	}
	if err := c.download(f, st); err != nil {
		os.Rename(backup, c.abs(f.Path))
		return err
	}
	return nil
}

// apiResolve settles a conflict for one file: keep=local uploads ours over the
// server's (theirs stays in history); keep=server backs ours up and downloads.
func (c *Client) apiResolve(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	rel, err := cleanRel(q.Get("path"))
	if err != nil || rel == "" {
		fail(w, errBadPath)
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.ensure(); err != nil {
		fail(w, err)
		return
	}
	st := c.loadState()
	defer st.save()
	files, _, _, err := c.compare(rel, st)
	if err != nil {
		fail(w, err)
		return
	}
	if len(files) != 1 || files[0].Path != rel {
		fail(w, fs.ErrNotExist)
		return
	}
	f := files[0]
	switch q.Get("keep") {
	case "local":
		if f.linfo == nil {
			fail(w, userErr("本地没有这个文件"))
			return
		}
		err = c.upload(f, st, limit(q.Get("user"), 40), "冲突时保留本地版本", "")
	case "server":
		backup := ""
		if f.linfo != nil {
			backup, err = c.backupLocal(rel)
		}
		if err == nil {
			delete(st.m, f.key)
			st.dirty = true
			if f.remote != nil {
				if err = c.download(f, st); err != nil && backup != "" {
					os.Rename(backup, c.abs(rel))
				}
			}
		}
		if err == nil {
			writeJSON(w, 200, map[string]any{"backup": backup})
			return
		}
	default:
		err = errBadPath
	}
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// apiOpen shows a folder in the file manager: the local copy of path, or with
// share=1 the server's shared folder itself.
func (c *Client) apiOpen(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	if r.URL.Query().Has("share") {
		openPath(c.share)
		writeJSON(w, 200, map[string]any{"path": c.share})
		return
	}
	c.mu.Lock()
	err = c.ensure()
	c.mu.Unlock()
	if err != nil {
		fail(w, err)
		return
	}
	p := c.abs(rel)
	for p != c.local { // nearest folder that exists
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			break
		}
		p = filepath.Dir(p)
	}
	openPath(p)
	writeJSON(w, 200, map[string]any{"path": p})
}

type place struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// places are the starting points of the folder picker: home, desktop,
// documents and, on Windows, every drive that answers quickly.
func places() []place {
	var out []place
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, place{"用户目录", home})
		for _, d := range [][2]string{{"桌面", "Desktop"}, {"文档", "Documents"}} {
			if fi, err := os.Stat(filepath.Join(home, d[1])); err == nil && fi.IsDir() {
				out = append(out, place{d[0], filepath.Join(home, d[1])})
			}
		}
	}
	if runtime.GOOS != "windows" {
		return append(out, place{"根目录 /", "/"})
	}
	ok := make([]chan bool, 26)
	for i := 2; i < 26; i++ { // C: .. Z:; a disconnected network drive must not stall the picker
		ok[i] = make(chan bool, 1)
		go func(i int) { _, err := os.Stat(string(rune('A'+i)) + `:\`); ok[i] <- err == nil }(i)
	}
	deadline := time.After(2 * time.Second)
	for i := 2; i < 26; i++ {
		select {
		case yes := <-ok[i]:
			if yes {
				d := string(rune('A' + i))
				out = append(out, place{d + ":", d + `:\`})
			}
		case <-deadline:
			return out
		}
	}
	return out
}

func absDir(p string) (string, error) {
	p = strings.Trim(strings.TrimSpace(p), `"'`)
	if runtime.GOOS == "windows" && len(p) == 2 && p[1] == ':' {
		p += `\`
	}
	if !filepath.IsAbs(p) {
		return "", userErr("请填写完整路径，例如 D:\\LanVault")
	}
	return filepath.Clean(p), nil
}

// apiDirs backs the page's folder picker (a web page cannot get a real path
// from the browser). With nearest=1 a missing path falls back to its closest
// existing parent.
func (c *Client) apiDirs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	out := struct {
		Path   string   `json:"path"`
		Parent string   `json:"parent"`
		Dirs   []string `json:"dirs"`
		Places []place  `json:"places"`
	}{Dirs: []string{}, Places: places()}
	if q.Get("path") == "" {
		writeJSON(w, 200, out)
		return
	}
	p, err := absDir(q.Get("path"))
	if err != nil {
		fail(w, err)
		return
	}
	for q.Has("nearest") {
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			break
		}
		if filepath.Dir(p) == p {
			break
		}
		p = filepath.Dir(p)
	}
	ds, err := os.ReadDir(p)
	if err != nil {
		fail(w, userErr("无法打开 "+p))
		return
	}
	for _, d := range ds {
		name := d.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "$") || name == "System Volume Information" {
			continue
		}
		isDir := d.IsDir()
		if !isDir && d.Type()&fs.ModeSymlink != 0 {
			fi, err := os.Stat(filepath.Join(p, name))
			isDir = err == nil && fi.IsDir()
		}
		if isDir {
			out.Dirs = append(out.Dirs, name)
		}
	}
	sort.Slice(out.Dirs, func(i, j int) bool { return strings.ToLower(out.Dirs[i]) < strings.ToLower(out.Dirs[j]) })
	out.Path = p
	if parent := filepath.Dir(p); parent != p {
		out.Parent = parent
	}
	writeJSON(w, 200, out)
}

// apiNewDir creates a folder from the picker.
func (c *Client) apiNewDir(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	parent, err := absDir(q.Get("path"))
	name := strings.TrimSpace(q.Get("name"))
	if err == nil && (name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:*?"<>|`)) {
		err = userErr("文件夹名称不合法")
	}
	if err != nil {
		fail(w, err)
		return
	}
	p := filepath.Join(parent, name)
	if err := os.MkdirAll(p, 0o755); err != nil {
		fail(w, userErr("无法新建文件夹："+err.Error()))
		return
	}
	writeJSON(w, 200, map[string]any{"path": p})
}

func openPath(p string) {
	start(map[string][]string{"windows": {"explorer", p}, "darwin": {"open", p}}, p)
}

// noBrowser, set with -ldflags "-X main.noBrowser=1", keeps test runs from opening a browser.
var noBrowser = ""

func openURL(u string) {
	if noBrowser != "" {
		return
	}
	start(map[string][]string{"windows": {"rundll32", "url.dll,FileProtocolHandler", u}, "darwin": {"open", u}}, u)
}

func start(byOS map[string][]string, arg string) {
	argv, ok := byOS[runtime.GOOS]
	if !ok {
		argv = []string{"xdg-open", arg}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	if err := cmd.Start(); err == nil {
		go cmd.Wait()
	}
}
