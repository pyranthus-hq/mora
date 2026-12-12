// gencask deterministically renders the dormant signed-Mora.app Homebrew Cask,
// or with --app status the Mora Status Cask.
// It does not publish or modify a tap.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/pyranthus-hq/mora/internal/appbundle"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("gencask", flag.ContinueOnError)
	fs.SetOutput(stderr)
	tag := fs.String("tag", "", "canonical release tag (vMAJOR.MINOR.PATCH)")
	checksums := fs.String("checksums", "", "path to checksums-app.txt")
	out := fs.String("out", "", "output Cask path, or - for stdout")
	autoUpdates := fs.Bool("auto-updates", false, "declare auto_updates true (refused until #294 acceptance)")
	fixture := fs.Bool("fixture", false, "synthetic packaging only")
	fixtureURL := fs.String("fixture-url", "", "loopback archive URL")
	fixtureSHA := fs.String("fixture-sha256", "", "archive SHA-256")
	archive := fs.String("archive", "", "validated production pair archive")
	sourceManifest := fs.String("pair-manifest", "", "output pair manifest")
	app := fs.String("app", "mora", "which Cask: mora (Mora.app) or status (Mora Status)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var pair []byte
	var body []byte
	var err error
	fixtureFlags, publicFlags := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "fixture", "fixture-url", "fixture-sha256":
			fixtureFlags = true
		case "tag", "checksums", "app", "auto-updates", "archive", "pair-manifest":
			publicFlags = true
		}
	})
	if fs.NArg() != 0 || *out == "" {
		fmt.Fprintln(stderr, "usage: gencask --tag TAG --checksums FILE --out PATH; or --fixture --fixture-url URL --fixture-sha256 SHA --out PATH")
		return 2
	}
	if fixtureFlags {
		if !*fixture || publicFlags {
			fmt.Fprintln(stderr, "gencask: fixture flags cannot be mixed with public modes")
			return 2
		}
		body, err = appbundle.GenerateFixtureCask(*fixtureURL, *fixtureSHA)
	} else {
		if *tag == "" || *checksums == "" || (*app != "mora" && *app != "status") || (*app == "status" && *autoUpdates) {
			fmt.Fprintln(stderr, "usage: gencask --tag TAG --checksums FILE --out PATH")
			return 2
		}
		manifest, openErr := os.Open(*checksums)
		if openErr != nil {
			fmt.Fprintf(stderr, "gencask: %v\n", openErr)
			return 1
		}
		defer manifest.Close()
		if *archive != "" || *sourceManifest != "" {
			if *archive == "" || *sourceManifest == "" || *out == "-" || *sourceManifest == *out || *app != "mora" || *autoUpdates {
				fmt.Fprintln(stderr, "gencask: pair requires archive, separate manifest and cask paths")
				return 2
			}
			data, e := os.ReadFile(*archive)
			if e != nil {
				fmt.Fprintln(stderr, e)
				return 1
			}
			body, pair, err = appbundle.GeneratePairCask(*tag, manifest, data, appbundle.CLILink)
		} else if *app == "status" {
			body, err = appbundle.GenerateStatusCask(*tag, manifest)
		} else {
			body, err = appbundle.GenerateCask(*tag, manifest, *autoUpdates)
		}
	}
	if err != nil {
		fmt.Fprintf(stderr, "gencask: %v\n", err)
		return 1
	}
	if *out == "-" {
		if _, err := stdout.Write(body); err != nil {
			fmt.Fprintf(stderr, "gencask: %v\n", err)
			return 1
		}
		return 0
	}
	if pair != nil {
		if err := atomicWrite(*sourceManifest, pair); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	if err := atomicWrite(*out, body); err != nil {
		fmt.Fprintf(stderr, "gencask: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "gencask: wrote %s (%d bytes)\n", *out, len(body))
	return 0
}

func atomicWrite(path string, body []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".mora-cask-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err = tmp.Write(body); err == nil {
		err = tmp.Chmod(0o644)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
