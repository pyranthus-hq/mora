package appbundle

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"debug/macho"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"path"
	"regexp"
	"strings"
)

const CLILink = "#{appdir}/Mora.app/Contents/MacOS/mora"

// PairProvenance is embedded as release-pair.json by the pair assembler. Both
// bundles must come from this one source revision; qualification is separate.
type PairProvenance struct {
	Source        string `json:"source"`
	StatusBackend string `json:"status_backend"`
}
type PairManifest struct {
	PairProvenance
	BundleIDs     []string `json:"bundle_ids"`
	Versions      []string `json:"app_versions"`
	CLIIdentity   string   `json:"cli_identity"`
	CLISHA256     string   `json:"cli_sha256"`
	ArchiveSHA256 string   `json:"archive_sha256"`
	CaskSHA256    string   `json:"cask_sha256"`
	Outstanding   []string `json:"outstanding"`
}

func digest(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// GeneratePairCask inspects bytes, never extracts or executes release input.
func GeneratePairCask(tag string, checksums io.Reader, archive []byte, link string) ([]byte, []byte, error) {
	old, err := GenerateCask(tag, checksums, false)
	if err != nil {
		return nil, nil, err
	}
	sha := digest(archive)
	if !bytes.Contains(old, []byte(`sha256 arm:   "`+sha+`"`)) {
		return nil, nil, fmt.Errorf("archive checksum mismatch")
	}
	if link != CLILink {
		return nil, nil, fmt.Errorf("wrong CLI link target")
	}
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, nil, fmt.Errorf("damaged companion bundle: %w", err)
	}
	files := map[string]*zip.File{}
	for _, f := range zr.File {
		n := strings.TrimSuffix(f.Name, "/")
		if path.Clean(n) != n || strings.HasPrefix(n, "/") || !f.Mode().IsRegular() && !f.FileInfo().IsDir() || (n != "release-pair.json" && !strings.HasPrefix(n, "Mora.app/") && !strings.HasPrefix(n, "Mora Status.app/") && n != "Mora.app" && n != "Mora Status.app") {
			return nil, nil, fmt.Errorf("unsafe archive member %q", f.Name)
		}
		if files[f.Name] != nil {
			return nil, nil, fmt.Errorf("duplicate archive member %q", f.Name)
		}
		files[f.Name] = f
	}
	read := func(n string) ([]byte, error) {
		f := files[n]
		if f == nil {
			return nil, fmt.Errorf("missing companion bundle member %s", n)
		}
		if f.UncompressedSize64 > 64<<20 {
			return nil, fmt.Errorf("damaged companion bundle: oversized %s", n)
		}
		r, e := f.Open()
		if e != nil {
			return nil, e
		}
		defer r.Close()
		b, e := io.ReadAll(io.LimitReader(r, 64<<20+1))
		return b, e
	}
	var cli []byte
	version := strings.TrimPrefix(tag, "v")
	ids := []string{"com.pyranthus.mora", "com.pyranthus.mora-status"}
	for i, app := range []string{"Mora.app", "Mora Status.app"} {
		present := false
		for name := range files {
			if strings.HasPrefix(name, app+"/") {
				present = true
				break
			}
		}
		if !present {
			return nil, nil, fmt.Errorf("missing companion bundle: %s", app)
		}
		b, e := read(app + "/Contents/Info.plist")
		if e != nil {
			return nil, nil, fmt.Errorf("damaged companion bundle: %w", e)
		}
		values, e := plistStrings(b)
		if e != nil {
			return nil, nil, fmt.Errorf("damaged companion bundle: %w", e)
		}
		exe := "mora"
		if i == 1 {
			exe = "Mora Status"
		}
		if values["CFBundleIdentifier"] != ids[i] || values["CFBundleShortVersionString"] != version || values["CFBundleVersion"] != version || values["CFBundleExecutable"] != exe {
			return nil, nil, fmt.Errorf("incompatible companion bundle: %s identity or version", app)
		}
		n := app + "/Contents/MacOS/" + exe
		b, e = read(n)
		if e != nil {
			return nil, nil, fmt.Errorf("damaged companion bundle: %w", e)
		}
		m, e := macho.NewFile(bytes.NewReader(b))
		if e != nil || m.Cpu != macho.CpuArm64 || files[n].Mode().Perm()&0111 == 0 {
			return nil, nil, fmt.Errorf("damaged companion bundle: %s executable", app)
		}
		if i == 0 {
			cli = b
		}
	}
	b, e := read("release-pair.json")
	if e != nil {
		return nil, nil, e
	}
	var p PairProvenance
	if json.Unmarshal(b, &p) != nil || !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(p.Source) {
		return nil, nil, fmt.Errorf("invalid pair source revision")
	}
	if p.StatusBackend != "Mora.app/Contents/MacOS/mora" {
		return nil, nil, fmt.Errorf("incompatible companion bundle: Status backend")
	}
	body := bytes.Replace(old, []byte(`  app "Mora.app"`), []byte("  app \"Mora.app\"\n  app \"Mora Status.app\""), 1)
	// Production pair is Apple silicon only; never advertise an uninspected Intel pair.
	start := bytes.Index(body, []byte("  arch arm:"))
	end := bytes.Index(body, []byte("  url "))
	header := fmt.Sprintf("  version %q\n  sha256 %q\n\n", version, sha)
	body = append(append(append([]byte{}, body[:start]...), []byte(header)...), body[end:]...)
	body = bytes.ReplaceAll(body, []byte("darwin_#{arch}_app.zip"), []byte("darwin_arm64_app.zip"))
	body = bytes.ReplaceAll(body, []byte("  depends_on :macos"), []byte("  depends_on :macos\n  depends_on arch: :arm64"))
	body = bytes.ReplaceAll(body, []byte("This installs the signed memory CLI app and the mora command, not the desktop companion."), []byte("This installs Mora.app, Mora Status.app and the mora command."))
	manifest := PairManifest{p, ids, []string{version, version}, "com.pyranthus.mora:mora", digest(cli), sha, digest(body), []string{"guest: real app identities", "guest: CLI link and version", "guest: Status-to-CLI handshake", "guest: upgrade", "guest: uninstall", "signing: signature of exact pair", "signing: notarization of exact pair"}}
	mb, err := json.MarshalIndent(manifest, "", "  ")
	return body, append(mb, '\n'), err
}

func plistStrings(b []byte) (map[string]string, error) {
	d := xml.NewDecoder(bytes.NewReader(b))
	values := map[string]string{}
	key := ""
	for {
		t, e := d.Token()
		if e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		s, ok := t.(xml.StartElement)
		if !ok {
			continue
		}
		if s.Name.Local == "key" {
			if e = d.DecodeElement(&key, &s); e != nil {
				return nil, e
			}
		} else if s.Name.Local == "string" {
			var v string
			if e = d.DecodeElement(&v, &s); e != nil {
				return nil, e
			}
			if key != "" {
				if _, ok := values[key]; ok {
					return nil, fmt.Errorf("duplicate plist key")
				}
				values[key] = v
				key = ""
			}
		}
	}
	if len(values) == 0 {
		return nil, fmt.Errorf("empty plist")
	}
	return values, nil
}
