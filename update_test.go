package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// withRelease points the updater at a fake GitHub serving one release whose
// files are signed with a fresh test key (or signWith, as signTag), and
// restores the real settings afterwards. served, if set, replaces what is
// actually downloaded, as an attacker would after signing.
func withRelease(t *testing.T, tag string, files, served map[string][]byte, signWith ed25519.PrivateKey, signTag string) {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	if signWith == nil {
		signWith = priv
	}
	if signTag == "" {
		signTag = tag
	}
	var sums strings.Builder
	for name, b := range files {
		h := sha256.Sum256(b)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(h[:]), name)
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(signWith, []byte("lanvault "+signTag+"\n"+sums.String())))
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	assets := []map[string]string{}
	serve := func(name string, b []byte) {
		mux.HandleFunc("/dl/"+name, func(w http.ResponseWriter, r *http.Request) { w.Write(b) })
		assets = append(assets, map[string]string{"name": name, "browser_download_url": srv.URL + "/dl/" + name})
	}
	if served == nil {
		served = files
	}
	for name, b := range served {
		serve(name, b)
	}
	serve("SHA256SUMS", []byte(sums.String()))
	serve("SHA256SUMS.sig", []byte(sig))
	mux.HandleFunc("/latest", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"tag_name": tag, "assets": assets})
	})
	oldURL, oldKey, oldVersion := releaseURL, updateKey, version
	releaseURL, updateKey, version = srv.URL+"/latest", base64.StdEncoding.EncodeToString(pub), "1.1.0"
	t.Cleanup(func() { releaseURL, updateKey, version = oldURL, oldKey, oldVersion })
}

func TestVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"v1.10.0", "1.9.0", true}, {"v1.1.0", "1.1.0", false}, {"v2.0.0-rc1", "1.0.0", false}, {"v1.2.0", "dev", false}} {
		if got := newer(c.a, c.b); got != c.want {
			t.Errorf("newer(%s, %s) = %v", c.a, c.b, got)
		}
	}
	for v, dev := range map[string]bool{"dev": true, "1.1.0-dev": true, "1.1.0": false} {
		version = v
		if devBuild() != dev {
			t.Errorf("devBuild(%s) != %v", v, dev)
		}
	}
	version = "dev"
}

func TestUpdateRefusesUntrustedReleases(t *testing.T) {
	prog := map[string][]byte{assetName(): []byte("new program")}
	_, otherKey, _ := ed25519.GenerateKey(rand.Reader)
	cases := []struct {
		name    string
		files   map[string][]byte
		served  map[string][]byte
		key     ed25519.PrivateKey
		signTag string
		want    string
	}{
		{"signed by someone else", prog, nil, otherKey, "", "签名无效"},
		{"an old signature relabelled as a newer tag", prog, nil, nil, "v1.0.0", "签名无效"},
		{"program swapped after signing", prog, map[string][]byte{assetName(): []byte("malware")}, nil, "", "校验不通过"},
		{"no program for this system", map[string][]byte{"lanvault-plan9-mips": []byte("x")}, nil, nil, "", "缺少"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			withRelease(t, "v1.2.0", c.files, c.served, c.key, c.signTag)
			before, _ := os.ReadFile(selfPath)
			_, err := (&updater{}).install(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want error containing %q", err, c.want)
			}
			if after, _ := os.ReadFile(selfPath); string(after) != string(before) {
				t.Fatal("the running program was modified")
			}
		})
	}
	t.Run("up to date", func(t *testing.T) {
		withRelease(t, "v1.1.0", prog, nil, nil, "")
		if _, err := (&updater{}).install(context.Background()); err != errUpToDate {
			t.Fatalf("got %v", err)
		}
	})
}

func TestUpdateInstallsAVerifiedRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the stand-in program")
	}
	// The stand-in "new program" answers -version like the real one.
	prog := []byte("#!/bin/sh\necho 1.2.0\n")
	withRelease(t, "v1.2.0", map[string][]byte{assetName(): prog}, nil, nil, "")
	old := selfPath
	selfPath = filepath.Join(t.TempDir(), "lanvault")
	t.Cleanup(func() { selfPath = old })
	os.WriteFile(selfPath, []byte("old program"), 0o755)

	tag, err := (&updater{}).install(context.Background())
	if err != nil || tag != "v1.2.0" {
		t.Fatalf("install: %q %v", tag, err)
	}
	if got, _ := os.ReadFile(selfPath); string(got) != string(prog) {
		t.Fatalf("program not replaced: %q", got)
	}

	// A new program that does not start is never put in place.
	withRelease(t, "v1.3.0", map[string][]byte{assetName(): []byte("#!/bin/sh\nexit 3\n")}, nil, nil, "")
	if _, err := (&updater{}).install(context.Background()); err == nil || !strings.Contains(err.Error(), "无法在本机运行") {
		t.Fatalf("broken program: %v", err)
	}
	if got, _ := os.ReadFile(selfPath); string(got) != string(prog) {
		t.Fatal("a broken update replaced the program")
	}
}
