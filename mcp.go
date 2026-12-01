// A built-in MCP (Model Context Protocol) endpoint so AI agents such as Claude
// Code can use the share: POST /mcp over Streamable HTTP, plain JSON replies.
// It serves the stateless 2026-07-28 revision and, for older clients, the
// initialize-based 2025 revisions. Tools only. Results are short text lines to
// keep token cost low, and file bytes travel by shell command, not through the chat.
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const mcpVersion = "2026-07-28"

var mcpLegacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26"}

const (
	readInlineMax = 32 << 10 // bigger text is offered as a download command
	listMax       = 200
	findMax       = 100
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

func (s *Store) handleMCP(w http.ResponseWriter, r *http.Request) {
	// A web page must not drive this endpoint from a colleague's browser.
	if o := r.Header.Get("Origin"); o != "" {
		if u, err := url.Parse(o); err != nil || !strings.EqualFold(u.Host, r.Host) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		return
	}
	if body = bytes.TrimSpace(body); len(body) > 0 && body[0] == '[' {
		rpcReply(w, 400, nil, nil, &rpcError{-32600, "batch requests are not supported", nil})
		return
	}
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  struct {
			Meta            map[string]json.RawMessage `json:"_meta"`
			Name            string                     `json:"name"`
			Arguments       json.RawMessage            `json:"arguments"`
			ProtocolVersion string                     `json:"protocolVersion"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		rpcReply(w, 400, nil, nil, &rpcError{-32700, "parse error", nil})
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		rpcReply(w, 400, req.ID, nil, &rpcError{-32600, "invalid request", nil})
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" { // a notification
		w.WriteHeader(http.StatusAccepted)
		return
	}

	// 2026-07-28 clients state their version on every request; older ones did
	// an initialize handshake instead.
	modern := false
	if raw, ok := req.Params.Meta["io.modelcontextprotocol/protocolVersion"]; ok {
		var v string
		json.Unmarshal(raw, &v)
		if v != mcpVersion {
			rpcReply(w, 400, req.ID, nil, &rpcError{-32022, "unsupported protocol version",
				map[string]any{"supported": append([]string{mcpVersion}, mcpLegacyVersions...), "requested": v}})
			return
		}
		if _, ok := req.Params.Meta["io.modelcontextprotocol/clientCapabilities"]; !ok {
			rpcReply(w, 400, req.ID, nil, &rpcError{-32602, "missing _meta io.modelcontextprotocol/clientCapabilities", nil})
			return
		}
		if r.Header.Get("MCP-Protocol-Version") != v || r.Header.Get("Mcp-Method") != req.Method ||
			(req.Method == "tools/call" && r.Header.Get("Mcp-Name") != req.Params.Name) {
			rpcReply(w, 400, req.ID, nil, &rpcError{-32020, "MCP headers do not match the request body", nil})
			return
		}
		modern = true
	}

	status, tools := 200, map[string]any{"tools": map[string]any{}}
	var result map[string]any
	var rerr *rpcError
	switch req.Method {
	case "initialize":
		v := mcpLegacyVersions[0]
		for _, lv := range mcpLegacyVersions {
			if req.Params.ProtocolVersion == lv {
				v = lv
			}
		}
		result = map[string]any{"protocolVersion": v, "capabilities": tools, "serverInfo": mcpServerInfo(), "instructions": s.mcpInstructions()}
	case "server/discover":
		result = map[string]any{"supportedVersions": []string{mcpVersion}, "capabilities": tools,
			"instructions": s.mcpInstructions(), "ttlMs": 60000, "cacheScope": "public"}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": mcpTools}
		if modern {
			result["ttlMs"], result["cacheScope"] = 3600000, "public"
		}
	case "tools/call":
		text, toolErr, known := s.callTool(r, req.Params.Name, req.Params.Arguments)
		if !known {
			rerr = &rpcError{-32602, "unknown tool: " + req.Params.Name, nil}
			break
		}
		result = map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": toolErr}
	default:
		rerr = &rpcError{-32601, "method not found: " + req.Method, nil}
		if modern {
			status = http.StatusNotFound
		}
	}
	if result != nil && modern {
		result["resultType"] = "complete"
		result["_meta"] = map[string]any{"io.modelcontextprotocol/serverInfo": mcpServerInfo()}
	}
	rpcReply(w, status, req.ID, result, rerr)
}

func rpcReply(w http.ResponseWriter, status int, id json.RawMessage, result any, e *rpcError) {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if len(id) == 0 {
		msg["id"] = nil
	}
	if e != nil {
		msg["error"] = e
	} else {
		msg["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(msg)
}

func mcpServerInfo() map[string]string {
	return map[string]string{"name": "lanvault", "title": "LanVault", "version": version}
}

func (s *Store) mcpInstructions() string {
	b := `LanVault: the team's LAN file share; every overwrite keeps the old version.
Paths are relative to the share root, with "/". Before overwriting, read the file and pass its vN as base_version; the write is refused if someone saved a newer version. Give each write a short note in the team's language. For binary or large files, use local_file and run the returned line for your shell. delete moves to the recycle bin; restore undoes it.`
	if n := s.notice(); n.Text != "" {
		b += "\n\nTeam rules (follow them):\n" + limit(n.Text, 2500)
	}
	return b
}

// ---------- tools ----------

// mcpTool declares a tool. Hints state only what differs from the protocol's
// defaults (not read-only, destructive, open world).
func mcpTool(name, desc string, props map[string]any, required []string, hints map[string]bool) map[string]any {
	schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		schema["required"] = required
	}
	ann := map[string]any{"openWorldHint": false}
	for k, v := range hints {
		ann[k] = v
	}
	return map[string]any{"name": name, "description": desc, "inputSchema": schema, "annotations": ann}
}

func str(desc string) map[string]any {
	if desc == "" {
		return map[string]any{"type": "string"}
	}
	return map[string]any{"type": "string", "description": desc}
}

var (
	readOnly = map[string]bool{"readOnlyHint": true}
	additive = map[string]bool{"destructiveHint": false} // old versions are kept
)

var mcpTools = []map[string]any{
	mcpTool("list", "List a folder: each file's current version, author and note. query searches names in all subfolders; deleted lists the recycle bin.",
		map[string]any{"path": str("Folder; empty = root."), "query": str("Name fragment, case-insensitive."), "deleted": map[string]any{"type": "boolean"}},
		nil, readOnly),
	mcpTool("read", "Read a text file (up to 32 KB) with its version vN. For binary or larger files, or with local_file, returns a shell command that saves it locally.",
		map[string]any{"path": str(""), "version": str(`e.g. "v2"; default: current.`), "local_file": str("Save to this local path.")},
		[]string{"path"}, readOnly),
	mcpTool("write", "Save a new version. Give content (text) or local_file (returns a shell upload command). Overwriting needs base_version = the vN you read; omit it only for new files.",
		map[string]any{"path": str(""), "note": str("One line, shown in history."), "content": str(""), "local_file": str(""), "base_version": str(`e.g. "v3".`)},
		[]string{"path", "note"}, additive),
	mcpTool("history", "A file's versions, newest first.",
		map[string]any{"path": str("")}, []string{"path"}, readOnly),
	mcpTool("restore", "Make an old version current (saved as a new version); without version, undelete from the recycle bin.",
		map[string]any{"path": str(""), "version": str(`e.g. "v2".`)}, []string{"path"}, additive),
	mcpTool("delete", "Move a file or folder to the recycle bin.",
		map[string]any{"path": str("")}, []string{"path"}, nil),
	mcpTool("activity", "Recent changes by everyone, newest first.",
		map[string]any{"since": str(`"2h", "3d" or "2026-12-01".`), "path": str("Only under this path."),
			"limit": map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "Default 30."}},
		nil, readOnly),
}

type toolArgs struct {
	Path        string  `json:"path"`
	Query       string  `json:"query"`
	Deleted     bool    `json:"deleted"`
	Version     string  `json:"version"`
	LocalFile   string  `json:"local_file"`
	Note        string  `json:"note"`
	Content     *string `json:"content"`
	BaseVersion string  `json:"base_version"`
	Since       string  `json:"since"`
	Limit       int     `json:"limit"`
}

// callTool runs a tool; problems the agent can fix come back as tool errors
// (isError) with a hint, so it can correct itself.
func (s *Store) callTool(r *http.Request, name string, raw json.RawMessage) (text string, isErr, known bool) {
	run := map[string]func(*http.Request, toolArgs) (string, error){
		"list": s.toolList, "read": s.toolRead, "write": s.toolWrite, "history": s.toolHistory,
		"restore": s.toolRestore, "delete": s.toolDelete, "activity": s.toolActivity,
	}[name]
	if run == nil {
		return "", false, false
	}
	var a toolArgs
	if len(raw) > 0 && string(raw) != "null" {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&a); err != nil {
			return "Invalid arguments: " + err.Error(), true, true
		}
	}
	out, err := run(r, a)
	if err != nil {
		return err.Error(), true, true
	}
	return out, false, true
}

func mcpUser(r *http.Request) string {
	if u := limit(r.URL.Query().Get("user"), 40); u != "" {
		return u
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return "AI@" + host
}

func humanSize(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

func stamp(ms int64) string { return time.UnixMilli(ms).Format("2006-01-02 15:04") }

func byLine(user, note string) string {
	switch {
	case user == "":
		return "—"
	case note == "":
		return user
	}
	return user + ": " + note
}

func needPath(p string, what string) (string, error) {
	rel, err := cleanRel(p)
	if err != nil || rel == "" {
		return "", fmt.Errorf("give the %s path relative to the share root, e.g. \"项目A/方案.docx\"", what)
	}
	return rel, nil
}

// versions returns rel's content versions (v1 = oldest) and the number of the
// current one (0 if the file does not exist). An edit made directly on the
// server is recorded first, so it gets its own number.
func (s *Store) versions(rel string) ([]Entry, int, error) {
	cur := ""
	if fi, err := os.Stat(s.abs(rel)); err == nil && !fi.IsDir() {
		h, err := s.current(rel, fi)
		if err != nil {
			return nil, 0, err
		}
		cur = h.V
	}
	ents, err := readLog(s.histDir(rel))
	var vs []Entry
	n := 0
	for _, e := range ents {
		if e.Act != "delete" {
			vs = append(vs, e)
			if e.V == cur {
				n = len(vs)
			}
		}
	}
	return vs, n, err
}

func parseV(v string, max int) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(v)), "v"))
	if err != nil || n < 1 || n > max {
		return 0, fmt.Errorf("unknown version %q; this file has v1..v%d (see history)", v, max)
	}
	return n, nil
}

// missing explains why rel does not exist: deleted (and restorable) or never there.
func (s *Store) missing(rel string) error {
	ents, _ := readLog(s.histDir(rel))
	if l, ok := last(ents); ok && l.Act == "delete" {
		return fmt.Errorf("%s was deleted by %s at %s and is in the recycle bin; use restore to bring it back", rel, l.User, stamp(l.Time))
	}
	return fmt.Errorf("no such file: %s (use list to find it)", rel)
}

// ---------- signed links for shell transfers ----------

// link builds an absolute URL for a shell transfer; with a password set it carries a
// signature valid for 15 minutes for exactly this resource, so the password
// itself never appears in the conversation.
func (s *Store) link(r *http.Request, p string, q url.Values, resource string) string {
	if s.pass != "" {
		exp := strconv.FormatInt(time.Now().Add(15*time.Minute).Unix(), 10)
		q.Set("exp", exp)
		q.Set("sig", s.mac(resource, exp))
	}
	u := "http://" + r.Host + p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func (s *Store) mac(resource, exp string) string {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(resource + "\n" + exp))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// signedOK accepts a request carrying a valid link signature instead of the password.
func (s *Store) signedOK(r *http.Request) bool {
	q := r.URL.Query()
	exp, sig := q.Get("exp"), q.Get("sig")
	if t, err := strconv.ParseInt(exp, 10, 64); err != nil || sig == "" || time.Now().Unix() > t {
		return false
	}
	var res string
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/f/"):
		rel, err := cleanRel(strings.TrimPrefix(r.URL.Path, "/f/"))
		if err != nil {
			return false
		}
		res = "f:" + rel
	case r.Method == http.MethodGet && r.URL.Path == "/api/version":
		rel, err := cleanRel(q.Get("path"))
		if err != nil {
			return false
		}
		res = "v:" + rel + ":" + q.Get("v")
	case r.Method == http.MethodPut && r.URL.Path == "/api/upload":
		rel, err := cleanRel(q.Get("path"))
		if err != nil {
			return false
		}
		res = "u:" + rel
	default:
		return false
	}
	return hmac.Equal([]byte(sig), []byte(s.mac(res, exp)))
}

func checkLocal(p string) error {
	if p == "" || strings.ContainsAny(p, "\x00\r\n") {
		return errors.New("local_file must be a path on one line")
	}
	return nil
}

// Transfer commands for the agent's own shell: bash/zsh on Linux, macOS and
// Git Bash on Windows, or PowerShell. The shell, not curl, opens the local
// file: curl.exe on Windows gets its arguments in the system code page, which
// often cannot spell a Chinese path. Paths and URLs (a file name may keep a $
// in the link) are single-quoted per shell, so any name works as typed.
// PowerShell reads and writes the file through .NET because -InFile and
// -OutFile treat [ ] as wildcards; the download writes nothing if it fails.
func shQuote(p string) string { return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'" }

// PowerShell also ends a single-quoted string at the typographic quotes ‘ ’ ‚ ‛.
var psQuoter = strings.NewReplacer("'", "''", "\u2018", "\u2018\u2018", "\u2019", "\u2019\u2019", "\u201a", "\u201a\u201a", "\u201b", "\u201b\u201b")

func psQuote(p string) string { return "'" + psQuoter.Replace(p) + "'" }

// psPath is the absolute path .NET needs, relative to PowerShell's location.
func psPath(p string) string { return "[IO.Path]::Combine($PWD.ProviderPath, " + psQuote(p) + ")" }

func downloadCmds(u, file string) string {
	return fmt.Sprintf("bash/zsh:   curl -fsS %s > %s && mv -f %s %s\nPowerShell: $r = Invoke-WebRequest -UseBasicParsing -ErrorAction Stop -Uri %s; [IO.File]::WriteAllBytes(%s, $r.RawContentStream.ToArray())",
		shQuote(u), shQuote(file+".part"), shQuote(file+".part"), shQuote(file), psQuote(u), psPath(file))
}

func uploadCmds(u, file string) string {
	return fmt.Sprintf("bash/zsh:   curl -sS -T - -H 'X-Lanvault: 1' %s < %s\nPowerShell: Invoke-RestMethod -Method Put -Headers @{'X-Lanvault'='1'} -Uri %s -Body ([IO.File]::ReadAllBytes(%s))",
		shQuote(u), shQuote(file), psQuote(u), psPath(file))
}

// ---------- the tools ----------

func (s *Store) toolList(r *http.Request, a toolArgs) (string, error) {
	rel, err := cleanRel(a.Path)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	switch {
	case a.Deleted:
		n := 0
		var total int64
		for _, g := range s.trash() {
			for _, f := range g.Files {
				if rel != "" && f.Path != rel && !strings.HasPrefix(f.Path, rel+"/") {
					continue
				}
				if n++; n <= listMax {
					fmt.Fprintf(&b, "%s  %s  deleted %s by %s\n", f.Path, humanSize(f.Size), stamp(g.Time), g.User)
				}
				total += f.Bytes
			}
		}
		if n == 0 {
			return "The recycle bin is empty.", nil
		}
		if n > listMax {
			fmt.Fprintf(&b, "… and %d more\n", n-listMax)
		}
		return fmt.Sprintf("Recycle bin: %d files, %s with their old versions. Bring one back with restore.\n", n, humanSize(total)) + b.String(), nil

	case a.Query != "":
		q, n := strings.ToLower(a.Query), 0
		filepath.WalkDir(s.abs(rel), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() && d.Name() == metaDir {
				return filepath.SkipDir
			}
			sub, _ := filepath.Rel(s.root, p)
			sub = filepath.ToSlash(sub)
			if sub == "." || sub == rel || !strings.Contains(strings.ToLower(d.Name()), q) {
				return nil
			}
			if n++; n > findMax {
				return nil
			}
			if d.IsDir() {
				b.WriteString(sub + "/\n")
			} else if info, err := os.Stat(p); err == nil {
				it := s.describe(sub, info)
				fmt.Fprintf(&b, "%s  %s  %s  v%d  %s\n", sub, humanSize(it.Size), stamp(it.MTime), it.Vers, byLine(it.User, it.Note))
			}
			return nil
		})
		if n == 0 {
			return fmt.Sprintf("Nothing named like %q under %s.", a.Query, "/"+rel), nil
		}
		if n > findMax {
			fmt.Fprintf(&b, "… and %d more; narrow the query or path\n", n-findMax)
		}
		return b.String(), nil
	}

	items, err := s.listDir(rel)
	if err != nil {
		if fi, e := os.Stat(s.abs(rel)); e == nil && !fi.IsDir() {
			return "", fmt.Errorf("%s is a file; use read or history", rel)
		}
		return "", fmt.Errorf("no such folder: /%s", rel)
	}
	dirs := 0
	for i, it := range items {
		if i == listMax {
			fmt.Fprintf(&b, "… and %d more\n", len(items)-listMax)
			break
		}
		if it.Dir {
			dirs++
			b.WriteString(it.Name + "/\n")
		} else {
			fmt.Fprintf(&b, "%s  %s  %s  v%d  %s\n", it.Name, humanSize(it.Size), stamp(it.MTime), it.Vers, byLine(it.User, it.Note))
		}
	}
	return fmt.Sprintf("/%s — %d folders, %d files\n", rel, dirs, len(items)-dirs) + b.String(), nil
}

func (s *Store) toolRead(r *http.Request, a toolArgs) (string, error) {
	rel, err := needPath(a.Path, "file")
	if err != nil {
		return "", err
	}
	if fi, err := os.Stat(s.abs(rel)); err == nil && fi.IsDir() {
		return "", fmt.Errorf("%s is a folder; use list", rel)
	}
	vs, cur, err := s.versions(rel)
	if err != nil {
		return "", err
	}
	n := cur
	if a.Version != "" {
		if n, err = parseV(a.Version, len(vs)); err != nil {
			return "", err
		}
	} else if cur == 0 {
		return "", s.missing(rel)
	}
	e := vs[n-1]
	file, dl := s.abs(rel), s.link(r, "/f/"+escapePath(rel), url.Values{"dl": {"1"}}, "f:"+rel)
	saveAs := path.Base(rel)
	if n != cur {
		file = filepath.Join(s.histDir(rel), e.V)
		dl = s.link(r, "/api/version", url.Values{"path": {rel}, "v": {e.V}}, "v:"+rel+":"+e.V)
		ext := path.Ext(saveAs)
		saveAs = fmt.Sprintf("%s_v%d%s", strings.TrimSuffix(saveAs, ext), n, ext)
	}
	f, err := os.Open(file)
	if err != nil {
		return "", fmt.Errorf("v%d of %s has no stored copy (removed by the -keep setting)", n, rel)
	}
	defer f.Close()
	fi, _ := f.Stat()
	head := fmt.Sprintf("%s  v%d%s  %s  %s  %s", rel, n, map[bool]string{true: " (current)"}[n == cur],
		humanSize(fi.Size()), stamp(e.Time), byLine(e.User, e.Note))
	if a.LocalFile != "" {
		if err := checkLocal(a.LocalFile); err != nil {
			return "", err
		}
		return head + "\nSave it with:\n" + downloadCmds(dl, a.LocalFile), nil
	}
	data, _ := io.ReadAll(io.LimitReader(f, readInlineMax+1))
	if len(data) > readInlineMax || !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return head + "\nBinary or over 32 KB; download with:\n" + downloadCmds(dl, saveAs), nil
	}
	return head + "\n---\n" + string(data), nil
}

func (s *Store) toolWrite(r *http.Request, a toolArgs) (string, error) {
	rel, err := needPath(a.Path, "file")
	if err != nil {
		return "", err
	}
	note := limit(a.Note, 500)
	if note == "" {
		return "", errors.New("note is required: one short line describing the change")
	}
	if (a.Content == nil) == (a.LocalFile == "") {
		return "", errors.New("give exactly one of content (text) or local_file (a file on your machine)")
	}
	base := ""
	fi, statErr := os.Stat(s.abs(rel))
	switch {
	case statErr == nil && fi.IsDir():
		return "", fmt.Errorf("%s is a folder", rel)
	case statErr == nil:
		vs, cur, err := s.versions(rel)
		if err != nil {
			return "", err
		}
		e := vs[cur-1]
		if a.BaseVersion == "" {
			return "", fmt.Errorf("%s already exists (v%d by %s, %s). Read it first, then write with base_version=\"v%d\"", rel, cur, e.User, stamp(e.Time), cur)
		}
		n, err := parseV(a.BaseVersion, len(vs))
		if err != nil {
			return "", err
		}
		if n != cur {
			return "", fmt.Errorf("conflict: %s is now v%d (%s, %s), newer than your v%d. Read v%d, merge your change into it and write again with base_version=\"v%d\"",
				rel, cur, byLine(e.User, e.Note), stamp(e.Time), n, cur, cur)
		}
		base = e.Hash
	case a.BaseVersion != "":
		return "", s.missing(rel)
	}
	user := mcpUser(r)

	if a.LocalFile != "" {
		if err := checkLocal(a.LocalFile); err != nil {
			return "", err
		}
		up := s.link(r, "/api/upload", url.Values{"path": {rel}, "note": {note}, "user": {user}, "base": {base}}, "u:"+rel)
		return "Upload with (prints {\"changed\":true}, or {\"error\":...} e.g. if someone saved a newer version meanwhile):\n" + uploadCmds(up, a.LocalFile), nil
	}

	tmp, sum, err := s.spool(strings.NewReader(*a.Content))
	if err != nil {
		return "", err
	}
	changed, err := s.commit(rel, tmp, Entry{Act: "upload", User: user, Note: note, Hash: sum}, &base)
	if err != nil {
		os.Remove(tmp)
		if errors.Is(err, errConflict) {
			return "", fmt.Errorf("conflict: someone saved %s a moment ago. Read it again and merge", rel)
		}
		return "", err
	}
	_, cur, _ := s.versions(rel)
	if !changed {
		return fmt.Sprintf("Unchanged: the content is identical to v%d, so no new version was made.", cur), nil
	}
	return fmt.Sprintf("Saved %s as v%d.", rel, cur), nil
}

func (s *Store) toolHistory(r *http.Request, a toolArgs) (string, error) {
	rel, err := needPath(a.Path, "file")
	if err != nil {
		return "", err
	}
	vs, cur, err := s.versions(rel)
	if err != nil {
		return "", err
	}
	if len(vs) == 0 {
		return "", s.missing(rel)
	}
	var b strings.Builder
	state := ""
	if cur == 0 {
		state = " (deleted: in the recycle bin)"
	}
	fmt.Fprintf(&b, "%s — %d versions%s\n", rel, len(vs), state)
	for i := len(vs) - 1; i >= 0; i-- {
		e, mark := vs[i], ""
		switch {
		case i+1 == cur:
			mark = "  current"
		case func() bool { _, err := os.Stat(filepath.Join(s.histDir(rel), e.V)); return err != nil }():
			mark = "  (no stored copy)"
		}
		note := ""
		if e.Note != "" {
			note = fmt.Sprintf("  %q", e.Note)
		}
		fmt.Fprintf(&b, "v%d  %s  %s  %s%s  %s%s\n", i+1, stamp(e.Time), e.User, e.Act, note, humanSize(e.Size), mark)
	}
	return b.String(), nil
}

func (s *Store) toolRestore(r *http.Request, a toolArgs) (string, error) {
	rel, err := needPath(a.Path, "file")
	if err != nil {
		return "", err
	}
	vs, cur, err := s.versions(rel)
	if err != nil {
		return "", err
	}
	e := Entry{User: mcpUser(r)}
	if a.Version == "" {
		if cur != 0 {
			return "", fmt.Errorf("%s exists (v%d); to go back to an older version pass version, e.g. \"v%d\"", rel, cur, max(cur-1, 1))
		}
		e.Note = "从回收站恢复"
		if _, err := s.undelete(rel, e); err != nil {
			return "", fmt.Errorf("cannot restore %s: %v", rel, err)
		}
		_, cur, _ = s.versions(rel)
		return fmt.Sprintf("Restored %s from the recycle bin as v%d.", rel, cur), nil
	}
	n, err := parseV(a.Version, len(vs))
	if err != nil {
		return "", err
	}
	if n == cur {
		return fmt.Sprintf("v%d is already the current version of %s.", n, rel), nil
	}
	e.Note = fmt.Sprintf("恢复到 v%d", n)
	if _, err := s.restore(rel, vs[n-1].V, e); err != nil {
		return "", err
	}
	_, now, _ := s.versions(rel)
	return fmt.Sprintf("Restored %s to the content of v%d; it is now v%d.", rel, n, now), nil
}

func (s *Store) toolDelete(r *http.Request, a toolArgs) (string, error) {
	rel, err := needPath(a.Path, "file or folder")
	if err != nil {
		return "", err
	}
	n, err := s.remove(rel, mcpUser(r))
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("no such file or folder: %s", rel)
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Moved %s to the recycle bin (%d files). restore brings it back.", rel, n), nil
}

func parseSince(v string) (int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	for unit, d := range map[string]time.Duration{"m": time.Minute, "h": time.Hour, "d": 24 * time.Hour} {
		if n, err := strconv.Atoi(strings.TrimSuffix(v, unit)); err == nil && strings.HasSuffix(v, unit) && n > 0 {
			return time.Now().Add(-time.Duration(n) * d).UnixMilli(), nil
		}
	}
	for _, layout := range []string{"2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, v, time.Local); err == nil {
			return t.UnixMilli(), nil
		}
	}
	return 0, fmt.Errorf("since must look like \"2h\", \"3d\" or \"2026-12-01\", got %q", v)
}

func (s *Store) toolActivity(r *http.Request, a toolArgs) (string, error) {
	from, err := parseSince(a.Since)
	if err != nil {
		return "", err
	}
	scope, err := cleanRel(a.Path)
	if err != nil {
		return "", err
	}
	n := a.Limit
	if n <= 0 {
		n = 30
	}
	n = min(n, 200)
	type group struct {
		e     Entry
		paths []string
	}
	var groups []*group
	for _, e := range s.recent(3000) {
		if e.Time < from {
			break
		}
		p := strings.TrimSuffix(e.Path, "/")
		if scope != "" && p != scope && !strings.HasPrefix(p, scope+"/") {
			continue
		}
		if g := groups; len(g) > 0 {
			l := g[len(g)-1]
			if e.Batch != "" && e.Batch == l.e.Batch && e.Act == l.e.Act && e.User == l.e.User {
				l.paths = append(l.paths, e.Path)
				continue
			}
		}
		if len(groups) == n {
			break
		}
		groups = append(groups, &group{e, []string{e.Path}})
	}
	if len(groups) == 0 {
		return "No changes found.", nil
	}
	var b strings.Builder
	for _, g := range groups {
		what := g.paths[0]
		if len(g.paths) > 1 {
			what = fmt.Sprintf("%d files: %s", len(g.paths), strings.Join(g.paths[:min(3, len(g.paths))], ", "))
			if len(g.paths) > 3 {
				what += ", …"
			}
		}
		switch g.e.Act {
		case "notice":
			what = "the team rules"
		case "update":
			what = "LanVault itself"
		}
		note := ""
		if g.e.Note != "" {
			note = fmt.Sprintf("  %q", g.e.Note)
		}
		fmt.Fprintf(&b, "%s  %s  %s  %s%s\n", stamp(g.e.Time), g.e.User, g.e.Act, what, note)
	}
	return b.String(), nil
}
