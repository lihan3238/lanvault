package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// env is one server with its built-in administrator mapping, as runServer wires it.
type env struct {
	t     *testing.T
	s     *Store
	c     *Client
	url   string
	local string
}

func newEnv(t *testing.T) *env { return newEnvPass(t, "") }

func newEnvPass(t *testing.T, pass string) *env {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "shared")
	s := &Store{root: root, meta: filepath.Join(root, metaDir)}
	for _, d := range []string{filepath.Join(s.meta, "hist"), filepath.Join(s.meta, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c := &Client{hc: &http.Client{}, share: root}
	ts := httptest.NewServer(s.routes(pass, c))
	t.Cleanup(ts.Close)
	c.server = ts.URL
	e := &env{t: t, s: s, c: c, url: ts.URL, local: filepath.Join(dir, "LanVault")}
	if err := c.setLocal(e.local); err != nil {
		t.Fatal(err)
	}
	return e
}

func vals(kv ...string) url.Values {
	q := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		q.Set(kv[i], kv[i+1])
	}
	return q
}

// send makes a request as the administrator (on the server machine) or as a
// colleague (another computer: a LAN Host header) and returns the status and
// raw body.
func (e *env) send(colleague bool, method, path string, q url.Values, body string) (int, []byte) {
	e.t.Helper()
	req, _ := http.NewRequest(method, e.url+path+"?"+q.Encode(), strings.NewReader(body))
	req.Header.Set("X-Lanvault", "1")
	if colleague {
		req.Host = "192.168.1.9:8080"
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// call decodes a JSON answer; for streamed answers (pull/push) the last line.
func (e *env) call(colleague bool, method, path string, kv ...string) (int, map[string]any) {
	e.t.Helper()
	code, b := e.send(colleague, method, path, vals(kv...), "")
	lines := bytes.Split(bytes.TrimSpace(b), []byte("\n"))
	m := map[string]any{}
	json.Unmarshal(lines[len(lines)-1], &m)
	return code, m
}

func (e *env) admin(method, path string, kv ...string) (int, map[string]any) {
	return e.call(false, method, path, kv...)
}

func (e *env) peer(method, path string, kv ...string) (int, map[string]any) {
	return e.call(true, method, path, kv...)
}

func (e *env) upload(path, content, user string, kv ...string) map[string]any {
	e.t.Helper()
	code, b := e.send(true, "PUT", "/api/upload", vals(append([]string{"path", path, "user", user}, kv...)...), content)
	m := map[string]any{}
	json.Unmarshal(b, &m)
	if code != 200 {
		e.t.Fatalf("upload %s: %d %s", path, code, b)
	}
	return m
}

func (e *env) serverFile(rel string) string {
	b, _ := os.ReadFile(e.s.abs(rel))
	return string(b)
}

func (e *env) localPath(rel string) string { return filepath.Join(e.local, filepath.FromSlash(rel)) }

func (e *env) localFile(rel string) string {
	b, _ := os.ReadFile(e.localPath(rel))
	return string(b)
}

func (e *env) writeLocal(rel, content string) {
	os.MkdirAll(filepath.Dir(e.localPath(rel)), 0o755)
	if err := os.WriteFile(e.localPath(rel), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func list(m map[string]any, key string) []map[string]any {
	var out []map[string]any
	arr, _ := m[key].([]any)
	for _, v := range arr {
		out = append(out, v.(map[string]any))
	}
	return out
}

func (e *env) history(rel string) []map[string]any {
	_, m := e.peer("GET", "/api/history", "path", rel)
	return list(m, "versions")
}

func (e *env) status(rel string) map[string]any {
	e.t.Helper()
	code, m := e.admin("GET", "/local/status", "path", rel)
	if code != 200 {
		e.t.Fatalf("status %s: %d %v", rel, code, m)
	}
	items, _ := m["items"].(map[string]any)
	return items
}

func statusOf(items map[string]any, name string) string {
	it, _ := items[name].(map[string]any)
	s, _ := it["status"].(string)
	return s
}

func summary(m map[string]any) map[string]any {
	s, _ := m["summary"].(map[string]any)
	return s
}

func TestVersioningDedupAndRestore(t *testing.T) {
	e := newEnv(t)
	if m := e.upload("报告/a.txt", "v1", "张三", "note", "初稿"); m["changed"] != true {
		t.Fatal(m)
	}
	e.upload("报告/a.txt", "v2", "李四")
	if m := e.upload("报告/a.txt", "v2", "李四"); m["changed"] != false {
		t.Fatalf("identical upload created a version: %v", m)
	}
	vs := e.history("报告/a.txt")
	if len(vs) != 2 || vs[0]["current"] != true || vs[1]["avail"] != true || vs[1]["note"] != "初稿" {
		t.Fatalf("history: %v", vs)
	}
	_, l := e.peer("GET", "/api/list", "path", "报告")
	if it := list(l, "entries")[0]; it["user"] != "李四" || it["vers"] != float64(2) {
		t.Fatalf("list: %v", it)
	}
	if code, m := e.peer("POST", "/api/restore", "path", "报告/a.txt", "v", vs[1]["v"].(string), "user", "王五"); code != 200 {
		t.Fatalf("restore: %d %v", code, m)
	}
	if got := e.serverFile("报告/a.txt"); got != "v1" {
		t.Fatalf("after restore: %q", got)
	}
	if vs := e.history("报告/a.txt"); len(vs) != 3 || vs[0]["act"] != "restore" || vs[1]["avail"] != true {
		t.Fatalf("history after restore: %v", vs)
	}
}

func TestEditOnServerIsKeptAsVersion(t *testing.T) {
	e := newEnv(t)
	e.upload("x.txt", "one", "a")
	os.WriteFile(e.s.abs("x.txt"), []byte("edited on the server"), 0o644)
	e.upload("x.txt", "two", "b")
	for _, v := range e.history("x.txt") {
		if v["act"] == "external" {
			_, b := e.send(true, "GET", "/api/version", vals("path", "x.txt", "v", v["v"].(string)), "")
			if string(b) != "edited on the server" {
				t.Fatalf("external version content: %q", b)
			}
			return
		}
	}
	t.Fatal("edit made directly on the server was not kept")
}

func TestTrashUndeleteAndPurge(t *testing.T) {
	e := newEnv(t)
	e.upload("a/x.txt", "x1", "u")
	e.upload("a/x.txt", "x2", "u")
	e.upload("a/b/y.txt", "y", "u")
	if code, _ := e.peer("POST", "/api/delete", "path", "a", "user", "同事"); code != 200 {
		t.Fatal("colleague cannot delete")
	}
	_, tr := e.peer("GET", "/api/trash")
	groups := list(tr, "groups")
	if len(groups) != 1 || len(list(groups[0], "files")) != 2 || tr["canPurge"] != false || tr["bytes"].(float64) <= 0 {
		t.Fatalf("trash as colleague: %v", tr)
	}
	if code, m := e.peer("POST", "/api/undelete", "batch", groups[0]["batch"].(string), "user", "同事"); code != 200 || m["restored"] != float64(2) {
		t.Fatalf("undelete: %d %v", code, m)
	}
	if e.serverFile("a/x.txt") != "x2" || e.serverFile("a/b/y.txt") != "y" {
		t.Fatal("files not back after undelete")
	}
	e.peer("POST", "/api/delete", "path", "a", "user", "同事")

	if code, _ := e.peer("POST", "/api/purge", "all", "1"); code != http.StatusForbidden {
		t.Fatalf("colleague purge: got %d, want 403", code)
	}
	if _, tr := e.admin("GET", "/api/trash"); tr["canPurge"] != true {
		t.Fatal("administrator should be allowed to purge")
	}
	if code, m := e.admin("POST", "/api/purge", "path", "a/b/y.txt", "user", "管理员"); code != 200 || m["purged"] != float64(1) {
		t.Fatalf("purge one: %d %v", code, m)
	}
	code, m := e.admin("POST", "/api/purge", "all", "1", "user", "管理员")
	if code != 200 || m["purged"] != float64(1) || m["freed"].(float64) <= 0 {
		t.Fatalf("purge all: %d %v", code, m)
	}
	if _, tr := e.peer("GET", "/api/trash"); len(list(tr, "groups")) != 0 {
		t.Fatalf("trash not empty: %v", tr)
	}
	if _, err := os.Stat(e.s.histDir("a/x.txt")); !os.IsNotExist(err) {
		t.Fatal("old versions still on disk after purge")
	}
	if code, _ := e.admin("POST", "/api/purge", "all", "1"); code != http.StatusConflict {
		t.Fatalf("purging an empty trash: got %d", code)
	}
	e.upload("a/x.txt", "fresh", "u")
	if vs := e.history("a/x.txt"); len(vs) != 1 {
		t.Fatalf("a re-created file inherited purged history: %v", vs)
	}
	// A file restored from the trash meanwhile is no longer purgeable.
	e.peer("POST", "/api/delete", "path", "a/x.txt", "user", "u")
	e.peer("POST", "/api/undelete", "path", "a/x.txt", "user", "u")
	if code, _ := e.admin("POST", "/api/purge", "path", "a/x.txt"); code != http.StatusConflict || e.serverFile("a/x.txt") != "fresh" {
		t.Fatalf("purge touched a restored file: %d", code)
	}
	_, act := e.peer("GET", "/api/activity")
	purges := 0
	for _, it := range list(act, "items") {
		if it["act"] == "purge" {
			purges++
		}
	}
	if purges != 2 {
		t.Fatalf("activity should record 2 purges, got %d", purges)
	}
}

func TestPathsAndRequestSafety(t *testing.T) {
	e := newEnv(t)
	if code, _ := e.peer("GET", "/api/list", "path", "../../etc"); code != http.StatusNotFound {
		t.Fatalf("traversal: %d", code)
	}
	if code, _ := e.peer("GET", "/api/list", "path", ".lanvault"); code != http.StatusBadRequest {
		t.Fatalf(".lanvault listing: %d", code)
	}
	if code, _ := e.send(true, "PUT", "/api/upload", vals("path", "x/.lanvault/evil"), "e"); code != http.StatusBadRequest {
		t.Fatalf("upload into .lanvault: %d", code)
	}
	if code, _ := e.peer("GET", "/api/version", "path", "a", "v", "../../x"); code != http.StatusBadRequest {
		t.Fatalf("bad version id: %d", code)
	}
	req, _ := http.NewRequest("POST", e.url+"/api/delete?path=x", nil) // no X-Lanvault: a cross-site form
	if resp, _ := http.DefaultClient.Do(req); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site post: %d", resp.StatusCode)
	}
	e.upload("p.html", "<script>alert(1)</script>", "u")
	resp, _ := http.Get(e.url + "/f/p.html")
	if !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatal("uploaded HTML must not open inline")
	}
	if code, _ := e.send(true, "PUT", "/api/upload", vals("path", "z.txt", "base", "deadbeef"), "z"); code != http.StatusConflict {
		t.Fatalf("upload expecting a file that does not exist: %d", code)
	}
	// A client may only replace the version it last saw (base); anything else is a conflict.
	e.upload("z.txt", "z1", "u")
	_, tree := e.peer("GET", "/api/tree", "path", "z.txt")
	seen := list(tree, "files")[0]["hash"].(string)
	e.upload("z.txt", "z2 by someone else", "u")
	if code, _ := e.send(true, "PUT", "/api/upload", vals("path", "z.txt", "base", seen), "z3"); code != http.StatusConflict {
		t.Fatalf("stale client overwrote a newer version: %d", code)
	}
	if e.serverFile("z.txt") != "z2 by someone else" {
		t.Fatal("newer version was replaced")
	}
	_, tree = e.peer("GET", "/api/tree", "path", "z.txt")
	if code, _ := e.send(true, "PUT", "/api/upload", vals("path", "z.txt", "base", list(tree, "files")[0]["hash"].(string)), "z3"); code != 200 {
		t.Fatalf("upload with the current base: %d", code)
	}
}

func TestNotice(t *testing.T) {
	e := newEnv(t)
	if _, n := e.peer("GET", "/api/notice"); n["text"] != "" {
		t.Fatalf("fresh notice: %v", n)
	}
	if code, _ := e.send(true, "POST", "/api/notice", vals(), "x"); code != http.StatusForbidden {
		t.Fatalf("colleague edits notice: %d", code)
	}
	if code, b := e.send(false, "POST", "/api/notice", vals("user", "管理员"), "1. 命名规范\r\n2. 先下载再修改"); code != 200 {
		t.Fatalf("admin edits notice: %d %s", code, b)
	}
	if _, n := e.peer("GET", "/api/notice"); n["text"] != "1. 命名规范\n2. 先下载再修改" || n["user"] != "管理员" || n["time"].(float64) <= 0 {
		t.Fatalf("notice seen by colleague: %v", n)
	}
}

func TestLocalFeaturesHiddenFromColleagues(t *testing.T) {
	e := newEnv(t)
	if _, m := e.peer("GET", "/local/info"); m["available"] != false {
		t.Fatalf("colleague sees local mapping: %v", m)
	}
	for _, p := range []string{"/local/status", "/local/dirs"} {
		if code, _ := e.peer("GET", p, "path", "/"); code != http.StatusNotFound {
			t.Fatalf("GET %s as colleague: %d", p, code)
		}
	}
	for _, p := range []string{"/local/pull", "/local/push", "/local/config", "/local/open", "/local/dirs", "/local/stop", "/local/update"} {
		if code, _ := e.peer("POST", p, "path", "/tmp", "name", "x", "local", "/tmp/x"); code != http.StatusNotFound {
			t.Fatalf("POST %s as colleague: %d", p, code)
		}
	}
	if _, m := e.admin("GET", "/local/info"); m["available"] != true || m["local"] != e.local {
		t.Fatalf("admin info: %v", m)
	}
}

func TestAdminMappingSync(t *testing.T) {
	e := newEnv(t)
	e.upload("项目/计划.docx", "v1", "同事")
	e.upload("项目/图/1.dwg", "d1", "同事")
	e.peer("POST", "/api/mkdir", "path", "项目/空", "user", "同事")

	if _, m := e.admin("POST", "/local/pull", "path", "", "user", "管理员"); summary(m)["ok"] != float64(2) {
		t.Fatalf("pull: %v", m)
	}
	if e.localFile("项目/计划.docx") != "v1" || e.localFile("项目/图/1.dwg") != "d1" {
		t.Fatal("pulled files missing")
	}
	if fi, err := os.Stat(e.localPath("项目/空")); err != nil || !fi.IsDir() {
		t.Fatal("empty server folder not created locally")
	}
	sfi, _ := os.Stat(e.s.abs("项目/计划.docx"))
	lfi, _ := os.Stat(e.localPath("项目/计划.docx"))
	if sfi.ModTime().UnixMilli() != lfi.ModTime().UnixMilli() {
		t.Fatal("modification time not kept on download")
	}
	if s := statusOf(e.status("项目"), "计划.docx"); s != stSame {
		t.Fatalf("after pull: %s", s)
	}

	e.writeLocal("项目/计划.docx", "admin edit")
	e.writeLocal("项目/新.txt", "new")
	os.MkdirAll(e.localPath("项目/本地空"), 0o755)
	if _, m := e.admin("POST", "/local/push", "path", "项目", "user", "管理员", "note", "整理"); summary(m)["ok"] != float64(2) {
		t.Fatalf("push: %v", m)
	}
	if e.serverFile("项目/计划.docx") != "admin edit" || e.serverFile("项目/新.txt") != "new" {
		t.Fatal("push did not reach the server")
	}
	if fi, err := os.Stat(e.s.abs("项目/本地空")); err != nil || !fi.IsDir() {
		t.Fatal("empty local folder not created on the server")
	}
	if vs := e.history("项目/计划.docx"); vs[0]["user"] != "管理员" || vs[0]["note"] != "整理" {
		t.Fatalf("push lost who/why: %v", vs[0])
	}

	e.upload("项目/图/1.dwg", "d2", "同事")
	if s := statusOf(e.status("项目/图"), "1.dwg"); s != stRemoteChanged {
		t.Fatalf("server update seen as %s", s)
	}
	e.admin("POST", "/local/pull", "path", "项目", "user", "管理员")
	if e.localFile("项目/图/1.dwg") != "d2" {
		t.Fatal("server update not downloaded")
	}

	// Both sides change the same file. An upload never overwrites the server;
	// a download takes the server's version and backs the local copy up.
	e.upload("项目/计划.docx", "theirs", "同事")
	e.writeLocal("项目/计划.docx", "mine")
	if s := statusOf(e.status("项目"), "计划.docx"); s != stConflict {
		t.Fatalf("conflict seen as %s", s)
	}
	_, m := e.admin("POST", "/local/push", "path", "项目", "user", "管理员")
	if c, _ := summary(m)["conflicts"].([]any); len(c) != 1 || e.serverFile("项目/计划.docx") != "theirs" {
		t.Fatalf("push over a conflict: %v / server %q", m, e.serverFile("项目/计划.docx"))
	}
	_, m = e.admin("POST", "/local/pull", "path", "项目", "user", "管理员")
	if o, _ := summary(m)["overwritten"].([]any); len(o) != 1 || o[0] != "项目/计划.docx" || e.localFile("项目/计划.docx") != "theirs" {
		t.Fatalf("pull over a conflict: %v / local %q", m, e.localFile("项目/计划.docx"))
	}
	backups, _ := filepath.Glob(filepath.Join(e.local, metaDir, "本地备份", "项目", "计划.*.docx"))
	if len(backups) != 1 {
		t.Fatalf("local copy not backed up: %v", backups)
	}
	if b, _ := os.ReadFile(backups[0]); string(b) != "mine" {
		t.Fatalf("backup holds %q", b)
	}
	if s := statusOf(e.status("项目"), "计划.docx"); s != stSame {
		t.Fatalf("after pull: %s", s)
	}

	e.upload("项目/计划.docx", "theirs1", "同事")
	e.writeLocal("项目/计划.docx", "mine")
	if code, m := e.admin("POST", "/local/resolve", "path", "项目/计划.docx", "keep", "local", "user", "管理员"); code != 200 {
		t.Fatalf("keep local: %d %v", code, m)
	}
	if e.serverFile("项目/计划.docx") != "mine" {
		t.Fatal("keep=local did not upload")
	}
	e.upload("项目/计划.docx", "theirs2", "同事")
	e.writeLocal("项目/计划.docx", "mine2")
	code, r := e.admin("POST", "/local/resolve", "path", "项目/计划.docx", "keep", "server", "user", "管理员")
	if code != 200 || e.localFile("项目/计划.docx") != "theirs2" {
		t.Fatalf("keep server: %d %v", code, r)
	}
	if b, err := os.ReadFile(r["backup"].(string)); err != nil || string(b) != "mine2" {
		t.Fatalf("local copy not backed up: %v %q", err, b)
	}
}

func TestPickerAndMappingGuards(t *testing.T) {
	e := newEnv(t)
	parent := filepath.Dir(e.local)
	if _, d := e.admin("GET", "/local/dirs", "path", filepath.Join(e.local, "a", "b"), "nearest", "1"); d["path"] != parent {
		t.Fatalf("nearest existing folder: %v", d["path"])
	}
	if code, _ := e.admin("POST", "/local/dirs", "path", parent, "name", "新映射"); code != 200 {
		t.Fatal("new folder from picker")
	}
	if code, _ := e.admin("POST", "/local/dirs", "path", parent, "name", "a/b"); code != http.StatusConflict {
		t.Fatal("bad folder name accepted")
	}
	for _, bad := range []string{filepath.Join(e.s.root, "sub"), filepath.Dir(e.s.root), e.s.root} {
		if code, _ := e.admin("POST", "/local/config", "local", bad); code != http.StatusConflict {
			t.Fatalf("mapping %s accepted although it overlaps the share", bad)
		}
	}
	if code, m := e.admin("POST", "/local/config", "local", filepath.Join(parent, "新映射")); code != 200 {
		t.Fatalf("choose mapping: %d %v", code, m)
	}
}

func TestZipKeepsTreeAndNames(t *testing.T) {
	e := newEnv(t)
	e.upload("包/中文名.txt", "内容", "u")
	e.upload("包/子/b.txt", "b", "u")
	_, body := e.send(true, "GET", "/api/zip", vals("path", "包"), "")
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range zr.File {
		if !strings.HasSuffix(f.Name, "/") {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			got[f.Name] = string(b)
		}
	}
	if got["包/中文名.txt"] != "内容" || got["包/子/b.txt"] != "b" {
		t.Fatalf("zip: %v", got)
	}
}

func TestConcurrentUploadsOfOneFile(t *testing.T) {
	e := newEnv(t)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			code, b := e.send(true, "PUT", "/api/upload", vals("path", "same.txt", "user", "u"), fmt.Sprintf("content %d", i))
			if code != 200 {
				t.Errorf("upload %d: %d %s", i, code, b)
			}
		}(i)
	}
	wg.Wait()
	vs := e.history("same.txt")
	if len(vs) != 12 {
		t.Fatalf("want 12 versions, got %d", len(vs))
	}
	for _, v := range vs[1:] {
		if v["avail"] != true {
			t.Fatalf("an old version is missing: %v", v)
		}
	}
}

func TestBackupsNeverOverwriteEachOther(t *testing.T) {
	e := newEnv(t)
	e.c.ensure()
	var got []string
	for _, content := range []string{"first", "second"} { // same second, same file
		e.writeLocal("a.txt", content)
		b, err := e.c.backupLocal("a.txt")
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, b)
	}
	for i, want := range []string{"first", "second"} {
		if b, _ := os.ReadFile(got[i]); string(b) != want {
			t.Fatalf("backup %d (%s) holds %q", i, got[i], b)
		}
	}
}
