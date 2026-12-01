// Updates from GitHub Releases, by hand from the admin page or automatically
// once a day. A release is installed only if its SHA256SUMS carries a valid
// signature from the maintainer's key below, bound to the release tag, the
// program matches its checksum, and the new program starts. Automatic updates
// fail silently and wait until nobody has changed files for a while; the
// restart lets in-flight requests finish first.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Overridable with -ldflags "-X main.name=value" (tests point them elsewhere).
var (
	releaseURL  = "https://api.github.com/repos/lihan3238/lanvault/releases/latest"
	updateKey   = "HRYy7L72PaO+WoSAvSqSXIns9oMHTUjRokvf8Ohwa2E=" // public half of the maintainer's signing key
	updateFirst = "10m"                                          // first automatic check after start
	updateEvery = "24h"
	updateQuiet = "5m" // install only when nobody changed files for this long
)

var errUpToDate = errors.New("已是最新版本")

// selfPath is this program's file, resolved at start (before any update moves it).
var selfPath = func() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	return p
}()

type updater struct {
	s       *Store
	srv     atomic.Pointer[http.Server]
	port    int
	mu      sync.Mutex // one check or install at a time
	auto    atomic.Bool
	latest  string
	checked time.Time
	lastErr string
}

func devBuild() bool { _, ok := semver(version); return !ok }

// semver parses "v1.2.3" / "1.2.3"; anything else (e.g. "dev", "1.2.0-rc1") is not a release.
func semver(v string) ([3]int, bool) {
	var out [3]int
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

func newer(tag, than string) bool {
	a, ok1 := semver(tag)
	b, ok2 := semver(than)
	if !ok1 || !ok2 {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func assetName() string {
	name := "lanvault-" + strings.Replace(runtime.GOOS, "darwin", "macos", 1) + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

type release struct {
	Tag    string `json:"tag_name"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

func (r *release) asset(name string) string {
	for _, a := range r.Assets {
		if a.Name == name {
			return a.URL
		}
	}
	return ""
}

func fetch(ctx context.Context, url string, max int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "lanvault/"+version)
	req.Header.Set("Accept", "application/vnd.github+json, application/octet-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, errors.New("连不上 GitHub")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("GitHub 返回 %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err == nil && int64(len(b)) > max {
		err = errors.New("文件过大")
	}
	return b, err
}

func latestRelease(ctx context.Context) (*release, error) {
	b, err := fetch(ctx, releaseURL, 1<<20)
	if err != nil {
		return nil, err
	}
	var r release
	if err := json.Unmarshal(b, &r); err != nil || r.Tag == "" {
		return nil, errors.New("无法识别 GitHub 的发布信息")
	}
	return &r, nil
}

// verified checks the release signature and returns the expected sha256 of name.
func verified(tag string, sums, sig []byte, name string) (string, error) {
	pub, err := base64.StdEncoding.DecodeString(updateKey)
	s, err2 := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sig)))
	if err != nil || err2 != nil || len(pub) != ed25519.PublicKeySize ||
		!ed25519.Verify(ed25519.PublicKey(pub), []byte("lanvault "+tag+"\n"+string(sums)), s) {
		return "", errors.New("发布签名无效，已拒绝安装")
	}
	for _, line := range strings.Split(string(sums), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == name {
			return f[0], nil
		}
	}
	return "", errors.New("这个版本没有适合本系统的程序")
}

// check asks GitHub for the latest release (at most once an hour unless forced).
func (u *updater) check(ctx context.Context, force bool) (*release, error) {
	if !force && time.Since(u.checked) < time.Hour {
		return &release{Tag: u.latest}, nil
	}
	r, err := latestRelease(ctx)
	u.checked = time.Now()
	if err != nil {
		u.lastErr = err.Error()
		return nil, err
	}
	u.latest, u.lastErr = r.Tag, ""
	return r, nil
}

// install downloads, verifies and swaps in the latest release. Callers hold u.mu.
func (u *updater) install(ctx context.Context) (string, error) {
	if devBuild() {
		return "", errors.New("开发版不自动更新")
	}
	r, err := u.check(ctx, true)
	if err != nil {
		return "", err
	}
	if !newer(r.Tag, version) {
		return "", errUpToDate
	}
	name := assetName()
	binURL, sumsURL, sigURL := r.asset(name), r.asset("SHA256SUMS"), r.asset("SHA256SUMS.sig")
	if binURL == "" || sumsURL == "" || sigURL == "" {
		return "", fmt.Errorf("%s 缺少 %s 或签名文件", r.Tag, name)
	}
	sums, err := fetch(ctx, sumsURL, 64<<10)
	if err != nil {
		return "", err
	}
	sig, err := fetch(ctx, sigURL, 4<<10)
	if err != nil {
		return "", err
	}
	want, err := verified(r.Tag, sums, sig, name)
	if err != nil {
		return "", err
	}
	bin, err := fetch(ctx, binURL, 256<<20)
	if err != nil {
		return "", err
	}
	if h := sha256.Sum256(bin); hex.EncodeToString(h[:]) != want {
		return "", errors.New("下载的程序校验不通过")
	}
	if err := replaceSelf(bin, strings.TrimPrefix(r.Tag, "v")); err != nil {
		return "", err
	}
	return r.Tag, nil
}

// replaceSelf puts the new program in place of the running one, after making
// sure it starts and reports the expected version.
func replaceSelf(bin []byte, want string) error {
	if selfPath == "" {
		return errors.New("找不到程序文件")
	}
	tmp := selfPath + ".new"
	if err := os.WriteFile(tmp, bin, 0o755); err != nil {
		return fmt.Errorf("无法写入程序目录：%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	out, err := exec.CommandContext(ctx, tmp, "-version").Output()
	cancel()
	if err != nil || strings.TrimSpace(string(out)) != want {
		os.Remove(tmp)
		return errors.New("新程序无法在本机运行，已放弃更新")
	}
	if runtime.GOOS == "windows" { // a running .exe can be renamed but not replaced
		old := selfPath + ".old"
		os.Remove(old)
		if err := os.Rename(selfPath, old); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("无法替换程序：%v", err)
		}
		if err := os.Rename(tmp, selfPath); err != nil {
			os.Rename(old, selfPath)
			return fmt.Errorf("无法替换程序：%v", err)
		}
		return nil
	}
	if err := os.Rename(tmp, selfPath); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("无法替换程序：%v", err)
	}
	return nil
}

// apply installs the latest release and restarts into it.
func (u *updater) apply(ctx context.Context) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	tag, err := u.install(ctx)
	if err != nil {
		return "", err
	}
	u.s.mu.Lock()
	u.s.feed(Entry{Act: "update", User: "系统", Note: "v" + strings.TrimPrefix(version, "v") + " → " + tag, Time: nowMs()})
	u.s.mu.Unlock()
	log.Printf("已更新到 %s，正在重启", tag)
	go func() {
		time.Sleep(500 * time.Millisecond) // let the reply reach the page
		u.restart()
	}()
	return tag, nil
}

// restart lets in-flight requests finish, then starts the new program on the
// same port. If that fails, it keeps serving with the program it has.
func (u *updater) restart() {
	srv := u.srv.Load()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	srv.Shutdown(ctx)
	cancel()
	err := restartSelf()
	log.Printf("重启失败，继续运行当前版本：%v", err)
	if ln, err := net.Listen("tcp", fmt.Sprintf(":%d", u.port)); err == nil {
		next := &http.Server{Handler: srv.Handler, ReadHeaderTimeout: srv.ReadHeaderTimeout}
		u.srv.Store(next)
		go next.Serve(ln)
	}
}

// loop tries once a day, at a moment when nobody has changed files for a while.
func (u *updater) loop() {
	first, _ := time.ParseDuration(updateFirst)
	every, _ := time.ParseDuration(updateEvery)
	quiet, _ := time.ParseDuration(updateQuiet)
	time.Sleep(first)
	var tried time.Time
	for ; ; time.Sleep(min(every, time.Minute)) {
		if !u.auto.Load() || devBuild() || time.Since(tried) < every ||
			u.s.writing.Load() > 0 || time.Since(time.UnixMilli(u.s.lastWrite.Load())) < quiet {
			continue
		}
		tried = time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		_, err := u.apply(ctx)
		cancel()
		if err != nil && !errors.Is(err, errUpToDate) {
			log.Printf("自动更新未完成（不影响使用）：%v", err)
		}
	}
}

// ---------- admin page ----------

func (s *Store) apiUpdateStatus(w http.ResponseWriter, r *http.Request) {
	u := s.upd
	if u == nil {
		writeJSON(w, 200, map[string]any{"current": version, "dev": true})
		return
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !devBuild() {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		u.check(ctx, r.URL.Query().Has("check"))
		cancel()
	}
	writeJSON(w, 200, map[string]any{
		"current": version, "latest": u.latest, "available": newer(u.latest, version),
		"checked": u.checked.UnixMilli(), "error": u.lastErr, "auto": u.auto.Load(), "dev": devBuild(),
	})
}

func (s *Store) apiUpdate(w http.ResponseWriter, r *http.Request) {
	u := s.upd
	if u == nil {
		fail(w, userErr("更新功能不可用"))
		return
	}
	q := r.URL.Query()
	if v := q.Get("auto"); v != "" {
		u.auto.Store(v == "1")
		cfg := loadConfig()
		on := v == "1"
		cfg.AutoUpdate = &on
		saveConfig(cfg)
		writeJSON(w, 200, map[string]any{"auto": on})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	tag, err := u.apply(ctx)
	if errors.Is(err, errUpToDate) {
		writeJSON(w, 200, map[string]any{"upToDate": true, "current": version})
		return
	}
	if err != nil {
		fail(w, userErr("更新失败："+err.Error()))
		return
	}
	writeJSON(w, 200, map[string]any{"restarting": tag})
}
