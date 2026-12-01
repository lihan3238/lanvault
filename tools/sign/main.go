// Command sign is the maintainer's release-signing tool. Running servers only
// install an update whose SHA256SUMS carries a valid signature from this key.
//
//	go run ./tools/sign -gen -key ~/.config/lanvault/release-ed25519.key   # once; prints the public key
//	go run ./tools/sign -key ~/.config/lanvault/release-ed25519.key -tag v1.2.0 dist
//
// The second form writes dist/SHA256SUMS for every dist/lanvault-* file and
// dist/SHA256SUMS.sig, the signature of "lanvault <tag>\n" + SHA256SUMS.
package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

func main() {
	gen := flag.Bool("gen", false, "create a new key file and print its public key")
	keyFile := flag.String("key", "", "private key file")
	tag := flag.String("tag", "", "release tag, e.g. v1.2.0")
	flag.Parse()
	if *keyFile == "" {
		die("-key is required")
	}
	if *gen {
		if _, err := os.Stat(*keyFile); err == nil {
			die(*keyFile + " already exists; refusing to overwrite a signing key")
		}
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		check(err)
		check(os.MkdirAll(filepath.Dir(*keyFile), 0o700))
		check(os.WriteFile(*keyFile, []byte(base64.StdEncoding.EncodeToString(priv)+"\n"), 0o600))
		fmt.Println(base64.StdEncoding.EncodeToString(pub))
		return
	}
	if *tag == "" || flag.NArg() != 1 {
		die("usage: sign -key FILE -tag vX.Y.Z DIST_DIR")
	}
	raw, err := os.ReadFile(*keyFile)
	check(err)
	priv, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(priv) != ed25519.PrivateKeySize {
		die("not a signing key: " + *keyFile)
	}
	dir := flag.Arg(0)
	names, err := filepath.Glob(filepath.Join(dir, "lanvault-*"))
	check(err)
	sort.Strings(names)
	var sums strings.Builder
	for _, n := range names {
		b, err := os.ReadFile(n)
		check(err)
		h := sha256.Sum256(b)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(h[:]), filepath.Base(n))
	}
	if len(names) == 0 {
		die("no lanvault-* files in " + dir)
	}
	sig := ed25519.Sign(ed25519.PrivateKey(priv), []byte("lanvault "+*tag+"\n"+sums.String()))
	check(os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums.String()), 0o644))
	check(os.WriteFile(filepath.Join(dir, "SHA256SUMS.sig"), []byte(base64.StdEncoding.EncodeToString(sig)+"\n"), 0o644))
	fmt.Printf("signed %d files for %s\n", len(names), *tag)
}

func check(err error) {
	if err != nil {
		die(err.Error())
	}
}

func die(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}
