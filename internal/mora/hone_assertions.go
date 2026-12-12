package mora

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func honeValidateAssertion(kind, path string, value any) error {
	switch kind {
	case "exit_code":
		n, ok := value.(float64)
		if !ok || n != float64(int(n)) {
			return errors.New("exit_code requires an integer value")
		}
	case "stdout_contains", "stdout_not_contains", "stderr_contains":
		if _, ok := value.(string); !ok {
			return errors.New("text assertion requires string value")
		}
	case "file_exists", "file_contains":
		if path == "" || filepath.IsAbs(path) || filepath.Clean(path) != path || path == ".." || strings.HasPrefix(path, "../") || strings.Contains(path, "\\") {
			return errors.New("unsafe assertion path")
		}
		if kind == "file_contains" {
			if _, ok := value.(string); !ok {
				return errors.New("file assertion requires string value")
			}
		}
	default:
		return errors.New("unsupported assertion type: " + kind)
	}
	return nil
}

func honeAssertions(task honeTask, o honeObservation, home string) bool {
	expected := 0
	for _, a := range task.Assertions {
		if a.Type == "exit_code" {
			expected = int(a.Value.(float64))
		}
	}
	if o.Exit != expected {
		return false
	}
	for _, a := range task.Assertions {
		value, _ := a.Value.(string)
		switch a.Type {
		case "stdout_contains":
			if !strings.Contains(o.Stdout, value) {
				return false
			}
		case "stdout_not_contains":
			if strings.Contains(o.Stdout, value) {
				return false
			}
		case "stderr_contains":
			if !strings.Contains(o.Stderr, value) {
				return false
			}
		case "file_exists", "file_contains":
			path := filepath.Join(home, a.Path)
			// A task cannot turn an assertion into a read of an unrelated host file.
			if honeNoSymlinks(path) != nil {
				return false
			}
			info, e := os.Stat(path)
			if e != nil || !info.Mode().IsRegular() {
				return false
			}
			if a.Type == "file_contains" {
				if info.Size() > 1<<20 {
					return false
				}
				data, e := os.ReadFile(path)
				if e != nil || !strings.Contains(string(data), value) {
					return false
				}
			}
		}
	}
	return true
}

// honeMissingObservation is consulted only after the ordinary assertion check
// fails. Affirmative substring matching remains the assertion's contract.
func honeMissingObservation(task honeTask, o honeObservation, home string) bool {
	remaining := task
	remaining.Assertions = nil
	missing := false
	for _, a := range task.Assertions {
		value, ok := a.Value.(string)
		if a.Type != "stdout_contains" || !ok || strings.Contains(o.Stdout, value) {
			remaining.Assertions = append(remaining.Assertions, a)
			continue
		}
		key, _, shaped := strings.Cut(value, "=")
		if !shaped || key == "" || strings.ContainsAny(key, "\r\n") {
			remaining.Assertions = append(remaining.Assertions, a)
			continue
		}
		observed := false
		for _, line := range strings.Split(o.Stdout, "\n") {
			if strings.HasPrefix(line, key+"=") {
				observed = true
				break
			}
		}
		if observed {
			remaining.Assertions = append(remaining.Assertions, a)
		} else {
			missing = true
		}
	}
	return missing && honeAssertions(remaining, o, home)
}

func honeVerdict(h honeHarness) (string, int) {
	if h.Evidence > 0 {
		return "NEEDS_HUMAN", 3
	}
	if h.Critical > 0 || h.Regressions > 0 {
		return "REJECTED", 2
	}
	if h.Failures > 0 {
		return "NEEDS_HUMAN", 3
	}
	return "READY_FOR_HUMAN_REVIEW", 0
}

// honeShow reads evidence without turning the saved evaluation outcome into a
// readback failure. All artifact paths are relative to the selected archive.
func honeShow(out io.Writer, state, id string) error {
	dir := ""
	for _, root := range []string{"hone-runs", "hone"} {
		candidate := filepath.Join(state, root, id)
		if e := honeNoSymlinks(candidate); e != nil {
			return honeError(out, 70, "INVALID_RECORD", e)
		}
		if _, e := os.Stat(candidate); e == nil {
			if dir != "" {
				return honeError(out, 70, "AMBIGUOUS_RECORD", errors.New("ambiguous run: ID exists under both archive roots"))
			}
			dir = candidate
		} else if !os.IsNotExist(e) {
			return honeError(out, 70, "INVALID_RECORD", e)
		}
	}
	if dir == "" {
		return honeError(out, 70, "UNKNOWN_RUN", fmt.Errorf("unknown run %s", id))
	}
	read := func(name string) ([]byte, error) {
		if filepath.IsAbs(name) || filepath.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") || strings.Contains(name, "\\") {
			return nil, fmt.Errorf("unsafe artifact %q", name)
		}
		path := filepath.Join(dir, name)
		if e := honeNoSymlinks(path); e != nil {
			return nil, e
		}
		info, e := os.Stat(path)
		if e != nil {
			return nil, fmt.Errorf("missing artifact %s: %w", name, e)
		}
		if !info.Mode().IsRegular() || info.Size() > 2<<20 {
			return nil, fmt.Errorf("invalid artifact %s", name)
		}
		return os.ReadFile(path)
	}
	name := "result.json"
	_, recordErr := os.Lstat(filepath.Join(dir, "record.json"))
	_, resultErr := os.Lstat(filepath.Join(dir, "result.json"))
	if recordErr == nil && resultErr == nil {
		return honeError(out, 70, "AMBIGUOUS_RECORD", errors.New("ambiguous run: both record.json and result.json"))
	}
	if recordErr == nil || os.IsNotExist(resultErr) && filepath.Base(filepath.Dir(dir)) == "hone" {
		name = "record.json"
	}
	data, e := read(name)
	if e != nil {
		return honeError(out, 70, "INVALID_RECORD", e)
	}
	var result map[string]any
	if e = json.Unmarshal(data, &result); e != nil || result == nil {
		return honeError(out, 70, "INVALID_RECORD", errors.New("malformed report"))
	}
	if result["run_id"] != id {
		return honeError(out, 70, "IDENTITY_MISMATCH", errors.New("identity mismatch: run id"))
	}
	if overall, ok := result["overall"].(string); !ok || overall == "" {
		return honeError(out, 70, "INVALID_RECORD", errors.New("malformed report or unsupported fixture"))
	}
	drona := false
	for _, marker := range []string{"v", "verdict_version", "policy", "completed_at", "global_reasons", "suite_hash"} {
		if _, exists := result[marker]; exists {
			drona = true
		}
	}
	if drona {
		_, nativeManifest := result["manifest"]
		if _, artifacts := result["artifacts"]; artifacts || nativeManifest || name == "record.json" {
			return honeError(out, 70, "AMBIGUOUS_RECORD", errors.New("ambiguous run: conflicting Drona and native markers"))
		}
		return honeShowDrona(out, id, result, func(name string) ([]byte, error) {
			b, err := read(name)
			if err != nil {
				return nil, fmt.Errorf("Drona archive: %w", err)
			}
			return b, nil
		})
	}
	var r struct {
		Manifest  honeManifest      `json:"manifest"`
		Artifacts map[string]string `json:"artifacts"`
	}
	if e = json.Unmarshal(data, &r); e != nil {
		return honeError(out, 70, "INVALID_RECORD", fmt.Errorf("malformed native record: %w", e))
	}
	if r.Artifacts == nil || len(r.Artifacts) == 0 || result["manifest"] == nil {
		return honeError(out, 70, "INVALID_RECORD", errors.New("malformed native record: missing artifacts or embedded manifest"))
	}
	if r.Manifest.RunID != id {
		return honeError(out, 70, "IDENTITY_MISMATCH", errors.New("identity mismatch: manifest run id"))
	}
	for name, hash := range r.Artifacts {
		b, e := read(name)
		if e != nil {
			return honeError(out, 70, "INVALID_RECORD", e)
		}
		if honeHash(b) != hash {
			return honeError(out, 70, "INVALID_RECORD", fmt.Errorf("tampered changed artifact %s: checksum mismatch", name))
		}
	}
	if name == "result.json" {
		required := []string{"manifest.json", "report.md"}
		if filepath.Base(filepath.Dir(dir)) == "hone-runs" {
			required = append(required, "records.jsonl")
		}
		for _, name := range required {
			if r.Artifacts[name] == "" {
				return honeError(out, 70, "INVALID_RECORD", fmt.Errorf("missing artifact digest %s", name))
			}
		}
	}
	if name == "record.json" {
		result["result"] = json.RawMessage(data)
		return honeReply(out, result, 0)
	}
	manifest, e := read("manifest.json")
	if e != nil {
		return honeError(out, 70, "INVALID_RECORD", e)
	}
	if !json.Valid(manifest) {
		return honeError(out, 70, "INVALID_RECORD", errors.New("malformed report manifest"))
	}
	report, e := read("report.md")
	if e != nil {
		return honeError(out, 70, "INVALID_RECORD", e)
	}
	if e = json.Unmarshal(data, &result); e != nil {
		return honeError(out, 70, "INVALID_RECORD", e)
	}
	// Keep unknown fields (including legacy source evidence) intact.
	result["result"] = json.RawMessage(data)
	result["manifest"] = json.RawMessage(manifest)
	result["report"] = string(report)
	return honeReply(out, result, 0)
}

// Drona v1 has no complete field or general artifact checksum map. Its report
// is a deterministic rendering of the saved verdict and policy. Do not infer
// checksums for arbitrary output artifacts that this format never recorded.
func honeShowDrona(out io.Writer, id string, result map[string]any, read func(string) ([]byte, error)) error {
	fail := func(kind, message string) error { return honeError(out, 70, kind, errors.New(message)) }
	if result["v"] != float64(1) || result["verdict_version"] != float64(1) {
		return fail("UNSUPPORTED_FORMAT", "unsupported Drona format version")
	}
	manifestBytes, err := read("manifest.json")
	if err != nil {
		return honeError(out, 70, "INVALID_RECORD", err)
	}
	var manifest map[string]any
	if json.Unmarshal(manifestBytes, &manifest) != nil || manifest == nil {
		return fail("INVALID_RECORD", "malformed record manifest.json")
	}
	if manifest["v"] != float64(1) {
		return fail("UNSUPPORTED_FORMAT", "unsupported Drona manifest version")
	}
	if manifest["run_id"] != id || manifest["suite_hash"] != result["suite_hash"] || result["suite_hash"] == nil {
		return fail("IDENTITY_MISMATCH", "identity mismatch: manifest run id or suite hash")
	}
	records, err := read("records.jsonl")
	if err != nil {
		return honeError(out, 70, "INVALID_RECORD", err)
	}
	complete := true
	harnesses, ok := result["harnesses"].(map[string]any)
	if !ok || len(harnesses) == 0 {
		return fail("UNSUPPORTED_FORMAT", "unsupported Drona harnesses")
	}
	for _, value := range harnesses {
		h, ok := value.(map[string]any)
		if !ok {
			return fail("INVALID_RECORD", "malformed record harness")
		}
		if h["evidence_errors"] != float64(0) {
			complete = false
		}
		pairs, ok := h["paired_tasks"].(float64)
		if !ok || pairs < 1 {
			complete = false
		}
		missing, ok := h["missing_pairs"].([]any)
		if !ok || len(missing) > 0 {
			complete = false
		}
	}
	evaluations := 0
	for _, line := range strings.Split(strings.TrimSpace(string(records)), "\n") {
		var row map[string]any
		if json.Unmarshal([]byte(line), &row) != nil || row == nil {
			return fail("INVALID_RECORD", "malformed record records.jsonl")
		}
		if row["v"] != float64(1) {
			return fail("UNSUPPORTED_FORMAT", "unsupported Drona record version")
		}
		if suite, ok := row["suite_hash"]; ok && suite != result["suite_hash"] {
			return fail("IDENTITY_MISMATCH", "identity mismatch: records suite hash")
		}
		if row["kind"] == "eval" {
			evaluations++
			if row["outcome"] != "pass" && row["outcome"] != "fail" {
				complete = false
			}
		}
	}
	if evaluations == 0 {
		return fail("UNSUPPORTED_FORMAT", "unsupported Drona records: no evaluations")
	}
	report, err := read("report.md")
	if err != nil {
		return honeError(out, 70, "INVALID_RECORD", err)
	}
	policy, ok := result["policy"].(string)
	if !ok {
		return fail("UNSUPPORTED_FORMAT", "unsupported Drona report policy")
	}
	expected := fmt.Sprintf("# Drona Hone run %s\n\nVerdict: **%s**\n\n%s\n\nThis result never applies or adopts a change.\n", id, result["overall"], policy)
	if string(report) != expected {
		return fail("TAMPERED_ARTIFACT", "tampered report.md: deterministic report mismatch")
	}
	// The raw result remains unchanged, including the absence of complete.
	raw, _ := json.Marshal(result)
	reply := map[string]any{}
	for k, v := range result {
		reply[k] = v
	}
	reply["complete"] = complete
	reply["result"] = json.RawMessage(raw)
	reply["manifest"] = json.RawMessage(manifestBytes)
	reply["records"] = string(records)
	reply["report"] = string(report)
	return honeReply(out, reply, 0)
}
