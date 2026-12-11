package mora

import (
	"encoding/json"
	"errors"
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

func honeShow(out io.Writer, state, id string) error {
	dir := filepath.Join(state, "hone-runs", id)
	if e := honeNoSymlinks(dir); e != nil {
		return honeError(out, 70, "INVALID_RECORD", e)
	}
	artifacts := map[string]json.RawMessage{}
	for _, name := range []string{"result", "manifest"} {
		path := filepath.Join(dir, name+".json")
		if e := honeNoSymlinks(path); e != nil {
			return honeError(out, 70, "INVALID_RECORD", e)
		}
		data, e := os.ReadFile(path)
		if e != nil {
			return honeError(out, 70, "UNKNOWN_RUN", e)
		}
		if !json.Valid(data) {
			return honeError(out, 70, "INVALID_RECORD", errors.New("invalid stored JSON"))
		}
		artifacts[name] = data
	}
	path := filepath.Join(dir, "report.md")
	if e := honeNoSymlinks(path); e != nil {
		return honeError(out, 70, "INVALID_RECORD", e)
	}
	report, e := os.ReadFile(path)
	if e != nil {
		return honeError(out, 70, "INVALID_RECORD", e)
	}
	var r honeRecord
	if e = json.Unmarshal(artifacts["result"], &r); e != nil {
		return honeError(out, 70, "INVALID_RECORD", e)
	}
	code := 0
	switch r.Overall {
	case "REJECTED":
		code = 2
	case "NEEDS_HUMAN":
		code = 3
	}
	return honeReply(out, map[string]any{"complete": r.Complete, "run_id": r.RunID, "overall": r.Overall, "adopted": false, "harnesses": r.Harnesses, "result": artifacts["result"], "manifest": artifacts["manifest"], "report": string(report)}, code)
}
