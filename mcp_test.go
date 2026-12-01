package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
)

type mcpClient struct {
	t      *testing.T
	url    string // .../mcp?user=...
	modern bool   // 2026-07-28 (per-request _meta) or a 2025 client
	auth   string
	id     int
}

func (e *env) mcpClient(modern bool) *mcpClient {
	return &mcpClient{t: e.t, url: e.url + "/mcp?user=测试AI", modern: modern}
}

// rpc sends one JSON-RPC request; hdr overrides or removes (empty value) headers.
func (c *mcpClient) rpc(method string, params map[string]any, hdr map[string]string) (int, map[string]any) {
	c.t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	h := map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream", "Authorization": c.auth}
	if c.modern {
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    mcpVersion,
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "test", "version": "1"},
		}
		h["MCP-Protocol-Version"], h["Mcp-Method"] = mcpVersion, method
		if method == "tools/call" {
			h["Mcp-Name"] = params["name"].(string)
		}
	}
	for k, v := range hdr {
		h[k] = v
	}
	c.id++
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params})
	req, _ := http.NewRequest("POST", c.url, bytes.NewReader(body))
	for k, v := range h {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	m := map[string]any{}
	json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func (c *mcpClient) tool(name string, args map[string]any) (string, bool) {
	c.t.Helper()
	code, m := c.rpc("tools/call", map[string]any{"name": name, "arguments": args}, nil)
	res, ok := m["result"].(map[string]any)
	if code != 200 || !ok {
		c.t.Fatalf("tools/call %s: %d %v", name, code, m)
	}
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	return text, res["isError"] == true
}

func (c *mcpClient) ok(name string, args map[string]any, want ...string) string {
	c.t.Helper()
	text, isErr := c.tool(name, args)
	if isErr {
		c.t.Fatalf("%s %v: unexpected error: %s", name, args, text)
	}
	for _, w := range want {
		if !strings.Contains(text, w) {
			c.t.Fatalf("%s %v: want %q in:\n%s", name, args, w, text)
		}
	}
	return text
}

func (c *mcpClient) fails(name string, args map[string]any, want string) string {
	c.t.Helper()
	text, isErr := c.tool(name, args)
	if !isErr || !strings.Contains(text, want) {
		c.t.Fatalf("%s %v: want error containing %q, got (isError=%v):\n%s", name, args, want, isErr, text)
	}
	return text
}

func rpcCode(m map[string]any) float64 {
	e, _ := m["error"].(map[string]any)
	c, _ := e["code"].(float64)
	return c
}

var curlURL = regexp.MustCompile(`'(http://[^']+)'`)

// runCurl does what the returned command would do: download, or upload a file.
func runCurl(t *testing.T, text string, upload []byte) (int, string) {
	t.Helper()
	m := curlURL.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no URL in:\n%s", text)
	}
	method, body := "GET", io.Reader(nil)
	if upload != nil {
		method, body = "PUT", bytes.NewReader(upload)
	}
	req, _ := http.NewRequest(method, m[1], body)
	req.Header.Set("X-Lanvault", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestMCPProtocolModern(t *testing.T) {
	e := newEnv(t)
	e.send(false, "POST", "/api/notice", vals("user", "管理员"), "文件命名：项目_内容_日期")
	c := e.mcpClient(true)

	code, m := c.rpc("server/discover", nil, nil)
	res, _ := m["result"].(map[string]any)
	if code != 200 || res["resultType"] != "complete" || !strings.Contains(res["instructions"].(string), "文件命名：项目_内容_日期") {
		t.Fatalf("discover: %d %v", code, m)
	}
	if v := res["supportedVersions"].([]any); v[0] != mcpVersion {
		t.Fatalf("supportedVersions: %v", v)
	}
	_, m = c.rpc("tools/list", nil, nil)
	tools := m["result"].(map[string]any)["tools"].([]any)
	var names []string
	for _, tl := range tools {
		names = append(names, tl.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "list,read,write,history,restore,delete,activity" {
		t.Fatalf("tools: %v", names)
	}

	if code, m := c.rpc("tools/list", nil, map[string]string{"Mcp-Method": "tools/call"}); code != 400 || rpcCode(m) != -32020 {
		t.Fatalf("header mismatch: %d %v", code, m)
	}
	bad := map[string]any{"_meta": map[string]any{"io.modelcontextprotocol/protocolVersion": "2099-01-01", "io.modelcontextprotocol/clientCapabilities": map[string]any{}}}
	c.modern = false // send our own _meta
	code, m = c.rpc("tools/list", bad, map[string]string{"MCP-Protocol-Version": "2099-01-01", "Mcp-Method": "tools/list"})
	if code != 400 || rpcCode(m) != -32022 {
		t.Fatalf("unsupported version: %d %v", code, m)
	}
	c.modern = true
	if code, m := c.rpc("tools/call", map[string]any{"name": "format_disk"}, nil); code != 200 || rpcCode(m) != -32602 {
		t.Fatalf("unknown tool: %d %v", code, m)
	}
	c.fails("list", map[string]any{"paht": "x"}, "unknown field")
}

func TestMCPProtocolLegacyAndTransport(t *testing.T) {
	e := newEnv(t)
	c := e.mcpClient(false)
	for _, tc := range []struct{ asked, got string }{{"2025-06-18", "2025-06-18"}, {"2024-11-05", "2025-11-25"}} {
		_, m := c.rpc("initialize", map[string]any{"protocolVersion": tc.asked, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "old", "version": "1"}}, nil)
		res := m["result"].(map[string]any)
		if res["protocolVersion"] != tc.got || res["instructions"] == "" || res["serverInfo"].(map[string]any)["name"] != "lanvault" {
			t.Fatalf("initialize %s: %v", tc.asked, res)
		}
	}
	if _, m := c.rpc("tools/list", nil, map[string]string{"MCP-Protocol-Version": "2025-06-18"}); len(m["result"].(map[string]any)["tools"].([]any)) != 7 {
		t.Fatalf("legacy tools/list: %v", m)
	}
	c.ok("list", nil, "0 folders, 0 files")

	post := func(body, ctype, origin string) int {
		req, _ := http.NewRequest("POST", e.url+"/mcp", strings.NewReader(body))
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, "application/json", ""); code != 202 {
		t.Fatalf("notification: %d", code)
	}
	if code := post(`[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, "application/json", ""); code != 400 {
		t.Fatalf("batch: %d", code)
	}
	if code := post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, "text/plain", ""); code != http.StatusUnsupportedMediaType {
		t.Fatalf("form-style post must be refused: %d", code)
	}
	if code := post(`{"jsonrpc":"2.0","id":1,"method":"ping"}`, "application/json", "http://evil.example"); code != http.StatusForbidden {
		t.Fatalf("cross-origin post must be refused: %d", code)
	}
}

func TestMCPToolsWorkflow(t *testing.T) {
	e := newEnv(t)
	c := e.mcpClient(true)
	c.ok("write", map[string]any{"path": "项目A/纪要.md", "content": "第一版", "note": "初稿"}, "Saved 项目A/纪要.md as v1")
	c.fails("write", map[string]any{"path": "项目A/纪要.md", "content": "盲写", "note": "x"}, `base_version="v1"`)
	c.fails("write", map[string]any{"path": "项目A/纪要.md", "content": "x"}, "note is required")
	c.ok("read", map[string]any{"path": "项目A/纪要.md"}, "v1 (current)", "测试AI: 初稿", "---\n第一版")

	c.ok("write", map[string]any{"path": "项目A/纪要.md", "content": "第二版", "note": "补充", "base_version": "v1"}, "as v2")
	e.upload("项目A/纪要.md", "同事改的第三版", "同事") // someone else saves v3 meanwhile
	c.fails("write", map[string]any{"path": "项目A/纪要.md", "content": "我的改动", "note": "x", "base_version": "v2"}, "conflict: 项目A/纪要.md is now v3")
	if e.serverFile("项目A/纪要.md") != "同事改的第三版" {
		t.Fatal("a stale write overwrote a colleague's version")
	}
	c.ok("write", map[string]any{"path": "项目A/纪要.md", "content": "同事改的第三版", "note": "x", "base_version": "v3"}, "Unchanged")

	c.ok("list", map[string]any{"path": "项目A"}, "/项目A — 0 folders, 1 files", "纪要.md", "v3", "同事")
	e.upload("项目A/子/深处/报价.xlsx", "x", "同事")
	c.ok("list", map[string]any{"query": "报价"}, "项目A/子/深处/报价.xlsx")
	c.ok("history", map[string]any{"path": "项目A/纪要.md"}, "3 versions", "v3", "current", `"补充"`, `"初稿"`)
	c.ok("read", map[string]any{"path": "项目A/纪要.md", "version": "v1"}, "---\n第一版")
	c.fails("read", map[string]any{"path": "项目A/纪要.md", "version": "v9"}, "v1..v3")

	c.ok("restore", map[string]any{"path": "项目A/纪要.md", "version": "v1"}, "it is now v4")
	if e.serverFile("项目A/纪要.md") != "第一版" {
		t.Fatal("restore did not bring back v1")
	}
	c.ok("delete", map[string]any{"path": "项目A/纪要.md"}, "recycle bin")
	c.fails("read", map[string]any{"path": "项目A/纪要.md"}, "is in the recycle bin")
	c.ok("list", map[string]any{"deleted": true}, "项目A/纪要.md")
	c.ok("restore", map[string]any{"path": "项目A/纪要.md"}, "from the recycle bin as v5")
	c.ok("activity", map[string]any{"since": "1h", "path": "项目A"}, "测试AI  restore", "同事  upload  项目A/子/深处/报价.xlsx")
	c.fails("activity", map[string]any{"since": "yesterday"}, "since must look like")
}

func TestMCPFilesTravelByShellCommand(t *testing.T) {
	for _, pass := range []string{"", "暗号"} {
		e := newEnvPass(t, pass)
		c := e.mcpClient(true)
		if pass != "" {
			c.auth = "Basic " + "eDrmmpflj7c=" // x:暗号
		}
		bin := []byte{0x50, 0x4b, 0x03, 0x04, 0, 1, 2, 3}
		os.MkdirAll(e.s.abs("图纸"), 0o755)
		os.WriteFile(e.s.abs("图纸/总图.dwg"), bin, 0o644)

		out := c.ok("read", map[string]any{"path": "图纸/总图.dwg"}, "Binary or over 32 KB", `> '总图.dwg.part' && mv -f '总图.dwg.part' '总图.dwg'`, `WriteAllBytes([IO.Path]::Combine($PWD.ProviderPath, '总图.dwg')`)
		if code, body := runCurl(t, out, nil); code != 200 || body != string(bin) {
			t.Fatalf("pass=%q: download link: %d %q", pass, code, body)
		}
		up := c.ok("write", map[string]any{"path": "图纸/总图.dwg", "local_file": `D:\work\总图.dwg`, "note": "改出入口", "base_version": "v1"},
			`< 'D:\work\总图.dwg'`, `ReadAllBytes([IO.Path]::Combine($PWD.ProviderPath, 'D:\work\总图.dwg'))`, `-H 'X-Lanvault: 1'`)
		if code, body := runCurl(t, up, []byte("new drawing")); code != 200 || !strings.Contains(body, `"changed":true`) {
			t.Fatalf("pass=%q: upload link: %d %s", pass, code, body)
		}
		if e.serverFile("图纸/总图.dwg") != "new drawing" {
			t.Fatal("upload did not land")
		}
		if code, _ := runCurl(t, up, []byte("stale")); code != http.StatusConflict {
			t.Fatalf("pass=%q: reusing a stale upload command must conflict, got %d", pass, code)
		}
		old := c.ok("read", map[string]any{"path": "图纸/总图.dwg", "version": "v1", "local_file": "/tmp/old.dwg"}, `> '/tmp/old.dwg.part'`)
		if code, body := runCurl(t, old, nil); code != 200 || body != string(bin) {
			t.Fatalf("pass=%q: old version link: %d", pass, code)
		}
		if pass != "" {
			if !strings.Contains(out, "sig=") || strings.Contains(out, pass) {
				t.Fatal("links must be signed and never contain the password")
			}
			tampered := strings.Replace(curlURL.FindStringSubmatch(out)[1], "%E6%80%BB", "%E6%80%BC", 1)
			if code, _ := runCurl(t, "'"+tampered+"'", nil); code != http.StatusUnauthorized {
				t.Fatalf("a signature must only open its own file, got %d", code)
			}
			if code, _ := c.rpc("tools/list", nil, map[string]string{"Authorization": "Basic eDp3cm9uZw=="}); code != http.StatusUnauthorized {
				t.Fatal("MCP must require the password")
			}
		}
	}
}
