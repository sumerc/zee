// Command localmodels is the CLI face of the localmodel registry
// (localmodel.go, the single source of truth). Two verbs, both thin projections
// of that registry:
//
//	localmodels download   fetch the prefetch models into the dev folder
//	                       (models/local/<Version>); used by `make build`.
//	localmodels manifest   print the registry as flat text (filename, sha256,
//	                       prefetch) — written to localmodel/manifest.txt by
//	                       `make manifest`, which install.sh reads.
package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"zee/localmodel"
)

func main() {
	cmd := ""
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "download":
		download()
	case "manifest":
		fmt.Print(localmodel.Manifest())
	default:
		fmt.Fprintln(os.Stderr, "usage: localmodels <download|manifest>")
		os.Exit(2)
	}
}

// download fetches the mandatory (PreFetch) models into the versioned dev folder.
// Opt-in models are skipped — fetch those from Settings… at runtime. Best-effort:
// a failure warns but never fails the build (a dev may copy the ggufs in
// manually, or the release isn't up yet).
func download() {
	dir := filepath.Join("models", "local", localmodel.Version)
	os.Setenv("ZEE_MODELS_DIR", dir) // force the dev folder regardless of cwd state

	var prefetch []localmodel.Model
	for _, m := range localmodel.All() {
		if !m.PreFetch {
			continue
		}
		prefetch = append(prefetch, m)
		if localmodel.Present(m) {
			fmt.Printf("✓ %s present\n", m.Filename)
			continue
		}
		fmt.Printf("↓ %s (%s)...\n", m.Filename, m.HumanSize())
		if err := localmodel.Download(m, nil); err != nil {
			fmt.Fprintf(os.Stderr, "  warning: %v\n", err)
			fmt.Fprintf(os.Stderr, "  place %s in %s/ manually, or publish the models-%s release\n",
				m.Filename, dir, localmodel.Version)
		}
	}
	writeStamp(dir, prefetch)
}

// writeStamp records in dir/.prefetch-stamp that every prefetch model is
// present: the SHA-256 of localmodel.go, then one "filename size" line per
// model. `make download-models` checks it in shell and skips this command while
// the registry and the file sizes still match. A missing model removes it.
func writeStamp(dir string, prefetch []localmodel.Model) {
	stamp := filepath.Join(dir, ".prefetch-stamp")
	src, err := os.ReadFile(filepath.Join("localmodel", "localmodel.go"))
	if err != nil {
		os.Remove(stamp)
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%x\n", sha256.Sum256(src))
	for _, m := range prefetch {
		if !localmodel.Present(m) {
			os.Remove(stamp)
			return
		}
		fmt.Fprintf(&b, "%s %d\n", m.Filename, m.SizeBytes)
	}
	tmp := stamp + ".tmp"
	if os.WriteFile(tmp, []byte(b.String()), 0o644) != nil || os.Rename(tmp, stamp) != nil {
		os.Remove(tmp)
	}
}
