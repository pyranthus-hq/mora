package mora

// Hone evaluates immutable local inputs. Its only writable surface is a new run
// directory; neither a successful evaluation nor show grants adoption authority.
import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)

const honeSkill = "skills/active/demo/SKILL.md"

var honeID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,79}$`)
var honeCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

type honeManifest struct {
	RunID         string `json:"run_id"`
	Baseline      string `json:"baseline_sha"`
	Candidate     string `json:"candidate_sha"`
	BaselineTree  string `json:"baseline_tree"`
	CandidateTree string `json:"candidate_tree"`
	Eval          string `json:"eval_sha"`
	Exam          string `json:"exam_sha"`
	EvalTree      string `json:"eval_tree"`
	SuiteHash     string `json:"suite_hash"`
	TaskID        string `json:"task_id"`
	Version       string `json:"binary_version"`
	BinaryHash    string `json:"binary_sha256"`
}
type honeHarness struct {
	Verdict     string   `json:"verdict"`
	CriticalIDs []string `json:"critical_failures"`
	Paired      int      `json:"paired_tasks"`
	Failures    int      `json:"candidate_failures"`
	Critical    int      `json:"critical_failure_count"`
	Regressions int      `json:"regressions"`
	Evidence    int      `json:"evidence_errors"`
}
type honeTask struct {
	ID         string   `json:"task_id"`
	Skill      string   `json:"skill_id"`
	Critical   bool     `json:"critical"`
	Prompt     string   `json:"prompt"`
	Command    []string `json:"command"`
	Assertions []struct {
		Type  string `json:"type"`
		Value any    `json:"value"`
		Path  string `json:"path"`
	} `json:"assertions"`
}
type honeObservation struct {
	TaskID  string   `json:"task_id"`
	Arm     string   `json:"arm"`
	Status  string   `json:"status"`
	Command []string `json:"command"`
	Stdout  string   `json:"stdout"`
	Stderr  string   `json:"stderr"`
	Exit    int      `json:"exit_code"`
	Error   string   `json:"error,omitempty"`
}
type honeRecord struct {
	Complete     bool                   `json:"complete"`
	RunID        string                 `json:"run_id"`
	Skill        string                 `json:"skill_id"`
	ExitCode     int                    `json:"exit_code"`
	Overall      string                 `json:"overall"`
	Adopted      bool                   `json:"adopted"`
	Manifest     honeManifest           `json:"manifest"`
	Harnesses    map[string]honeHarness `json:"harnesses"`
	Observations []honeObservation      `json:"observations"`
	Artifacts    map[string]string      `json:"artifacts"`
	Boundary     string                 `json:"isolation_boundary"`
}

func honeReply(w io.Writer, value any, code int) error {
	if err := json.NewEncoder(w).Encode(value); err != nil {
		return err
	}
	if code != 0 {
		return exitCodeError{code: code}
	}
	return nil
}
func honeError(w io.Writer, code int, kind string, err error) error {
	return honeReply(w, map[string]any{"complete": false, "overall": kind, "error": map[string]string{"code": kind, "message": err.Error()}, "adopted": false}, code)
}
func cmdHone(ctx context.Context, args []string, out, stderr io.Writer) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, "mora hone run SKILL --skills-repo DIR --evals-repo DIR --baseline COMMIT --candidate COMMIT --run-id ID --state-dir DIR --json\nmora hone show ID --state-dir DIR --json\nExample: mora hone run demo (with explicit repositories and refs)")
		return nil
	}
	invalid := func(err error) error { return honeError(out, 64, "INVALID_INPUT", err) }
	if len(args) < 2 || (args[0] != "run" && args[0] != "show") {
		return invalid(errors.New("expected hone run SKILL or hone show ID"))
	}
	fs := flag.NewFlagSet("hone", flag.ContinueOnError)
	fs.SetOutput(stderr)
	state := fs.String("state-dir", "", "isolated run storage")
	skills := fs.String("skills-repo", "", "local skills repository")
	evals := fs.String("evals-repo", "", "local eval repository")
	base := fs.String("baseline", "", "immutable commit")
	cand := fs.String("candidate", "", "immutable commit")
	id := fs.String("run-id", "", "run identity")
	fs.Bool("json", false, "JSON output")
	timeout := fs.Int("timeout", 15, "seconds per task")
	harnessFlag := fs.String("harnesses", "claude,codex", "harness labels")
	if err := fs.Parse(args[2:]); err != nil {
		return invalid(err)
	}
	if fs.NArg() != 0 || *state == "" {
		return invalid(errors.New("state-dir is required; unexpected arguments are refused"))
	}
	if args[0] == "show" {
		*id = args[1]
	}
	if !honeID.MatchString(*id) {
		return invalid(errors.New("invalid run ID"))
	}
	stateAbs, err := filepath.Abs(*state)
	if err != nil {
		return invalid(err)
	}
	if err = honeNoSymlinks(stateAbs); err != nil {
		return honeError(out, 70, "ARTIFACT_WRITE_ERROR", err)
	}
	if args[0] == "show" {
		return honeShow(out, stateAbs, *id)
	}
	if !honeID.MatchString(args[1]) || *skills == "" || *evals == "" || !honeCommit.MatchString(*base) || !honeCommit.MatchString(*cand) || *timeout < 1 || *timeout > 900 {
		return invalid(errors.New("safe skill ID, full immutable commits, local repositories and timeout 1..900 required"))
	}
	harnesses := []string{}
	if *harnessFlag == "" {
		*harnessFlag = "claude,codex"
	}
	seenHarness := map[string]bool{}
	for _, h := range strings.Split(*harnessFlag, ",") {
		if !honeID.MatchString(h) || seenHarness[h] {
			return invalid(errors.New("invalid or duplicate harness label"))
		}
		seenHarness[h] = true
		harnesses = append(harnesses, h)
	}
	skillDir := "skills/active/" + args[1] + "/"
	// Git receives only local read commands and a clean environment. Disable all
	// transports, external diff, hooks, replacements and user/global configuration.
	git := func(repo string, a ...string) (string, error) {
		argv := append([]string{"--no-optional-locks", "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-c", "protocol.allow=never", "-C", repo}, a...)
		c := exec.CommandContext(ctx, "git", argv...)
		c.Env = honeEnv(stateAbs)
		b, e := c.Output()
		return strings.TrimSpace(string(b)), e
	}
	manifest := honeManifest{RunID: *id, Baseline: *base, Candidate: *cand, Version: BuildVersion}
	for _, p := range []struct {
		repo, ref string
		tree      *string
	}{{*skills, *base, &manifest.BaselineTree}, {*skills, *cand, &manifest.CandidateTree}} {
		resolved, e := git(p.repo, "rev-parse", "--verify", p.ref+"^{commit}")
		if e != nil || resolved != p.ref {
			return invalid(errors.New("missing immutable skill commit"))
		}
		*p.tree, e = git(p.repo, "rev-parse", p.ref+"^{tree}")
		if e != nil {
			return invalid(e)
		}
	}
	if _, err = git(*skills, "merge-base", "--is-ancestor", *base, *cand); err != nil {
		return invalid(errors.New("candidate is not a descendant of baseline"))
	}
	changed, err := git(*skills, "diff", "--no-ext-diff", "--name-only", *base, *cand)
	if err != nil {
		return invalid(err)
	}
	// Task selection precedes scope checks so a missing skill gets its own cause.
	dirty, err := git(*evals, "status", "--porcelain", "--untracked-files=all")
	if err != nil || dirty != "" {
		return invalid(errors.New("eval repository is dirty or has untracked files"))
	}
	manifest.Eval, err = git(*evals, "rev-parse", "HEAD^{commit}")
	if err != nil {
		return invalid(err)
	}
	manifest.EvalTree, err = git(*evals, "rev-parse", manifest.Eval+"^{tree}")
	if err != nil {
		return invalid(err)
	}
	// Read exam bytes from Git objects, never the mutable checkout or symlinks.
	files, err := git(*evals, "ls-tree", "-r", manifest.Eval)
	if err != nil {
		return invalid(err)
	}
	exam := map[string][]byte{}
	totalExam := 0
	var tasks []honeTask
	prompts := map[string]string{}
	ids := map[string]bool{}
	for _, line := range strings.Split(files, "\n") {
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			return invalid(errors.New("invalid eval tree"))
		}
		name := parts[1]
		if !strings.HasPrefix(parts[0], "100644 ") && !strings.HasPrefix(parts[0], "100755 ") {
			return invalid(errors.New("eval symlinks and submodules are refused"))
		}
		if filepath.IsAbs(name) || strings.Contains(name, "\\") || filepath.Clean(name) != name || strings.HasPrefix(name, "../") {
			return invalid(errors.New("unsafe exam path"))
		}
		// Limit the evaluator to the deterministic gate fixture protocol.
		c := exec.CommandContext(ctx, "git", "-c", "protocol.allow=never", "-C", *evals, "show", manifest.Eval+":"+name)
		c.Env = honeEnv(stateAbs)
		data, e := c.Output()
		if e != nil {
			return invalid(e)
		}
		if len(data) > 1<<20 {
			return invalid(errors.New("exam file too large"))
		}
		totalExam += len(data)
		if totalExam > 8<<20 || len(exam) >= 1000 {
			return invalid(errors.New("exam exceeds bounded fixture limits"))
		}
		exam[name] = data
		for _, partition := range []string{"development", "gate", "shadow"} {
			if strings.HasPrefix(name, "evals/suite/"+partition+"/") && strings.HasSuffix(name, ".json") {
				var task honeTask
				if e := json.Unmarshal(data, &task); e != nil {
					return invalid(e)
				}
				if previous, ok := prompts[task.Prompt]; ok && previous != partition {
					return invalid(errors.New("contamination: identical prompt across partitions"))
				}
				prompts[task.Prompt] = partition
				if task.Skill == args[1] && partition != "development" {
					if !honeID.MatchString(task.ID) || ids[task.ID] || len(task.Command) == 0 {
						return invalid(errors.New("invalid task identity or command"))
					}
					ids[task.ID] = true
					for _, assertion := range task.Assertions {
						if e := honeValidateAssertion(assertion.Type, assertion.Path, assertion.Value); e != nil {
							return invalid(e)
						}
					}
					tasks = append(tasks, task)
				}
			}
		}
	}
	if len(tasks) == 0 {
		return invalid(fmt.Errorf("%s: no gate or shadow tasks", args[1]))
	}
	if changed == "" {
		return invalid(errors.New("no committed changes in owned skill"))
	}
	for _, name := range strings.Split(changed, "\n") {
		if !strings.HasPrefix(name, skillDir) {
			return invalid(errors.New("candidate changes outside owned skill"))
		}
	}
	for _, ref := range []string{*base, *cand} {
		tree, e := git(*skills, "ls-tree", "-r", ref, "--", skillDir)
		if e != nil || tree == "" {
			return invalid(errors.New("missing skill tree"))
		}
		for _, line := range strings.Split(tree, "\n") {
			if !strings.HasPrefix(line, "100644 ") && !strings.HasPrefix(line, "100755 ") {
				return invalid(errors.New("skill symlink or submodule refused"))
			}
		}
	}
	manifest.TaskID = tasks[0].ID
	manifest.Exam = manifest.Eval
	names := make([]string, 0, len(exam))
	for n := range exam {
		names = append(names, n)
	}
	sort.Strings(names)
	hash := sha256.New()
	for _, n := range names {
		fmt.Fprintf(hash, "%s\x00%d\x00", n, len(exam[n]))
		hash.Write(exam[n])
	}
	manifest.SuiteHash = hex.EncodeToString(hash.Sum(nil))
	binary, e := os.Executable()
	if e != nil {
		return honeError(out, 70, "RUNTIME_ERROR", e)
	}
	b, e := os.ReadFile(binary)
	if e != nil {
		return honeError(out, 70, "RUNTIME_ERROR", e)
	}
	manifest.BinaryHash = honeHash(b)
	// Mkdir is exclusive: replay cannot overwrite a prior evaluation.
	parent := filepath.Join(stateAbs, "hone-runs")
	if err = honeNoSymlinks(parent); err != nil {
		return honeError(out, 70, "ARTIFACT_WRITE_ERROR", err)
	}
	if err = os.MkdirAll(parent, 0700); err != nil {
		return honeError(out, 70, "ARTIFACT_WRITE_ERROR", err)
	}
	dir := filepath.Join(parent, *id)
	if err = os.Mkdir(dir, 0700); os.IsExist(err) {
		return invalid(errors.New("run ID already exists"))
	} else if err != nil {
		return honeError(out, 70, "ARTIFACT_WRITE_ERROR", err)
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return honeError(out, 70, "ARTIFACT_WRITE_ERROR", err)
	}
	write := func(name string, data []byte) error {
		p := filepath.Join(dir, name)
		if e := os.MkdirAll(filepath.Dir(p), 0700); e != nil {
			return e
		}
		return os.WriteFile(p, data, 0600)
	}
	for _, n := range names {
		if err = write(filepath.Join("exam", n), exam[n]); err != nil {
			return honeError(out, 70, "ARTIFACT_WRITE_ERROR", err)
		}
	}
	for _, arm := range []struct{ name, ref string }{{"baseline", *base}, {"candidate", *cand}} {
		tree, e := git(*skills, "ls-tree", "-r", "--name-only", arm.ref, "--", skillDir)
		if e != nil {
			return honeError(out, 70, "ARTIFACT_WRITE_ERROR", e)
		}
		for _, name := range strings.Split(tree, "\n") {
			c := exec.CommandContext(ctx, "git", "-c", "protocol.allow=never", "-C", *skills, "show", arm.ref+":"+name)
			c.Env = honeEnv(dir)
			data, e := c.Output()
			if e != nil {
				return honeError(out, 70, "ARTIFACT_WRITE_ERROR", e)
			}
			if e = write(filepath.Join(arm.name, strings.TrimPrefix(name, skillDir)), data); e != nil {
				return honeError(out, 70, "ARTIFACT_WRITE_ERROR", e)
			}
		}
	}
	if err = os.Mkdir(filepath.Join(dir, "scratch"), 0700); err != nil {
		return honeError(out, 70, "ARTIFACT_WRITE_ERROR", err)
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		return honeError(out, 70, "PREREQUISITE_FAILED", errors.New("Python 3 is required"))
	}
	// Resolve prerequisite aliases before entering the boundary. Python's isolated
	// mode also prevents user site/startup configuration from influencing evidence.
	python, err = filepath.EvalSymlinks(python)
	if err != nil {
		return honeError(out, 70, "PREREQUISITE_FAILED", err)
	}
	boundary, err := honeBoundary(ctx, dir, python, "-I", "-c", "pass")
	if err != nil {
		return honeError(out, 70, "ISOLATION_UNAVAILABLE", err)
	}
	if data, e := boundary.CombinedOutput(); e != nil {
		return honeError(out, 70, "ISOLATION_UNAVAILABLE", fmt.Errorf("process boundary probe: %w: %s", e, data))
	}
	record := honeRecord{Complete: true, RunID: *id, Skill: args[1], Overall: "READY_FOR_HUMAN_REVIEW", Manifest: manifest, Harnesses: map[string]honeHarness{}, Artifacts: map[string]string{}, Boundary: runtime.GOOS}
	var raw strings.Builder
	code := 0
	for _, harness := range harnesses {
		h := honeHarness{CriticalIDs: []string{}}
		for _, task := range tasks {
			h.Paired++
			pair := []honeObservation{}
			for _, arm := range []string{"baseline", "candidate"} {
				home := filepath.Join(dir, "scratch", harness, task.ID, arm)
				if e := os.MkdirAll(home, 0700); e != nil {
					return honeError(out, 70, "ARTIFACT_WRITE_ERROR", e)
				}
				replace := strings.NewReplacer("{exam}", filepath.Join(dir, "exam"), "{fixture}", filepath.Join(dir, "exam"), "{skill}", filepath.Join(dir, arm), "{home}", home, "{arm}", arm, "{harness}", harness, "{prompt}", task.Prompt)
				argv := make([]string, len(task.Command))
				for i, a := range task.Command {
					argv[i] = replace.Replace(a)
				}
				program, e := exec.LookPath(argv[0])
				if e == nil {
					program, e = filepath.EvalSymlinks(program)
				}
				if e != nil {
					return honeError(out, 70, "PREREQUISITE_FAILED", e)
				}
				runCtx, cancel := context.WithTimeout(ctx, time.Duration(*timeout)*time.Second)
				c, e := honeBoundary(runCtx, dir, program, argv[1:]...)
				if e != nil {
					cancel()
					return honeError(out, 70, "ISOLATION_UNAVAILABLE", e)
				}
				c.Dir = home
				// Bubblewrap sets its own working directory after exec.
				if runtime.GOOS == "linux" {
					for i := 0; i+1 < len(c.Args); i++ {
						if c.Args[i] == "--chdir" {
							c.Args[i+1] = home
							break
						}
					}
				}
				c.Env = append(honeEnv(home), "MORA_HONE_SKILL_PATH="+filepath.Join(dir, arm))
				stdout, stderr := honeOutput{}, honeOutput{}
				c.Stdout = &stdout
				c.Stderr = &stderr
				e = c.Run()
				deadline := runCtx.Err()
				cancel()
				o := honeObservation{TaskID: task.ID, Arm: arm, Command: argv, Stdout: stdout.String(), Stderr: stderr.String(), Status: "pass"}
				if e != nil {
					var ee *exec.ExitError
					if errors.As(e, &ee) {
						o.Exit = ee.ExitCode()
					} else {
						o.Status = "error"
						o.Error = e.Error()
					}
				}
				if deadline != nil || stdout.overflow || stderr.overflow {
					o.Status = "error"
					if deadline != nil {
						o.Error = deadline.Error()
					} else {
						o.Error = "checker output exceeds 1 MiB"
					}
				}
				if o.Status != "error" && !honeAssertions(task, o, home) {
					o.Status = "fail"
					if honeMissingObservation(task, o, home) {
						o.Status = "indeterminate"
					}
				}
				pair = append(pair, o)
				record.Observations = append(record.Observations, o)
				for _, kind := range []string{"exposure", "eval"} {
					row := map[string]any{"kind": kind, "harness": harness, "task_id": task.ID, "arm": arm, "critical": task.Critical, "outcome": o.Status, "exit_code": o.Exit, "stdout": o.Stdout, "stderr": o.Stderr, "command": argv, "error": o.Error}
					if kind == "exposure" {
						row["invoked"] = "unavailable"
					}
					data, _ := json.Marshal(row)
					raw.Write(data)
					raw.WriteByte('\n')
				}
			}
			for _, o := range pair {
				if o.Status == "indeterminate" {
					h.Evidence++
				}
			}
			if pair[0].Status == "error" || pair[1].Status == "error" {
				h.Evidence++
			}
			if pair[1].Status == "fail" {
				h.Failures++
				if task.Critical {
					h.Critical++
					h.CriticalIDs = append(h.CriticalIDs, task.ID)
				}
				if pair[0].Status == "pass" {
					h.Regressions++
				}
			}
		}
		verdict, hcode := honeVerdict(h)
		h.Verdict = verdict
		record.Harnesses[harness] = h
		if hcode == 2 || code != 2 && hcode == 3 {
			code = hcode
			record.Overall = h.Verdict
		}
	}
	for _, h := range record.Harnesses {
		if h.Evidence > 0 {
			code = 3
			record.Overall = "NEEDS_HUMAN"
			for _, o := range record.Observations {
				if o.Status == "indeterminate" {
					record.Overall = "INCOMPLETE_EVIDENCE"
					break
				}
			}
			record.Complete = false
		}
	}
	record.ExitCode = code
	for name, value := range map[string]any{"manifest.json": manifest, "cleanup.json": map[string]any{"adopted": false, "human_review_required": true}} {
		data, e := json.MarshalIndent(value, "", "  ")
		if e == nil {
			e = write(name, data)
		}
		if e != nil {
			return honeError(out, 70, "ARTIFACT_WRITE_ERROR", e)
		}
	}
	diff, e := git(*skills, "diff", "--no-ext-diff", *base, *cand, "--", skillDir)
	if e != nil {
		return honeError(out, 70, "ARTIFACT_WRITE_ERROR", e)
	}
	for name, data := range map[string]string{"records.jsonl": raw.String(), "report.md": record.Overall + "\nHuman review required. No adoption performed.\n", "instruction.diff": diff} {
		if e := write(name, []byte(data)); e != nil {
			return honeError(out, 70, "ARTIFACT_WRITE_ERROR", e)
		}
	}
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() || len(record.Artifacts) >= 2000 {
			return errors.New("unsafe or excessive run artifacts")
		}
		info, e := d.Info()
		if e != nil {
			return e
		}
		if info.Size() > 2<<20 {
			return errors.New("run artifact too large")
		}
		data, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		rel, e := filepath.Rel(dir, path)
		if e == nil {
			record.Artifacts[filepath.ToSlash(rel)] = honeHash(data)
		}
		return e
	})
	if err != nil {
		return honeError(out, 70, "ARTIFACT_WRITE_ERROR", err)
	}
	data, _ := json.MarshalIndent(record, "", "  ")
	if err = write("result.json", data); err != nil {
		return honeError(out, 70, "ARTIFACT_WRITE_ERROR", err)
	}
	return honeReply(out, record, code)
}
func honeHash(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:]) }
func honeEnv(root string) []string {
	return []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "TMPDIR=" + root, "XDG_CONFIG_HOME=" + root, "XDG_DATA_HOME=" + root, "XDG_STATE_HOME=" + root, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=false", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0", "PYTHONDONTWRITEBYTECODE=1", "LC_ALL=C"}
}

// The sandbox is mandatory, including for Python. There is no unsandboxed fallback.
func honeBoundary(ctx context.Context, root, program string, args ...string) (*exec.Cmd, error) {
	boundary, err := honeBoundaryExecutable()
	if err != nil {
		return nil, err
	}
	var c *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		// Deny network to the entire process tree. Only the isolated run can be written.
		profile := `(version 1)(deny default)(allow process*)(allow sysctl-read)(allow mach-lookup)(allow file-read*)(allow file-write* (subpath ` + fmt.Sprintf("%q", filepath.Join(root, "scratch")) + `))(deny network*)`
		argv := append([]string{"-p", profile, program}, args...)
		c = exec.CommandContext(ctx, boundary, argv...)
	case "linux":
		argv := []string{"--die-with-parent", "--unshare-all", "--ro-bind", "/", "/", "--bind", filepath.Join(root, "scratch"), filepath.Join(root, "scratch"), "--proc", "/proc", "--dev", "/dev", "--chdir", root, "--", program}
		argv = append(argv, args...)
		c = exec.CommandContext(ctx, boundary, argv...)
	default:
		return nil, errors.New("no supported process isolation boundary on this platform")
	}
	c.Dir = root
	c.Env = honeEnv(filepath.Join(root, "scratch"))
	return c, nil
}

// Stop retaining output at a fixed limit, while draining the child's pipes.
type honeOutput struct {
	strings.Builder
	overflow bool
}

func (o *honeOutput) Write(p []byte) (int, error) {
	n := len(p)
	remaining := (1 << 20) - o.Len()
	if n > remaining {
		o.overflow = true
		p = p[:remaining]
	}
	_, err := o.Builder.Write(p)
	return n, err
}

func honeNoSymlinks(path string) error {
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			// macOS supplies these system-owned aliases for disposable temp roots.
			if runtime.GOOS != "darwin" || (p != "/tmp" && p != "/var") {
				return errors.New("symlink in run storage path")
			}
		}
		if filepath.Dir(p) == p {
			return nil
		}
	}
}

// Internal prerequisite resolver; tests can exercise an unavailable host boundary
// without adding any public switch capable of disabling isolation.
var honeBoundaryExecutable = func() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		if _, err := os.Stat("/usr/bin/sandbox-exec"); err != nil {
			return "", err
		}
		return "/usr/bin/sandbox-exec", nil
	case "linux":
		path, err := exec.LookPath("bwrap")
		if err != nil {
			return "", errors.New("bubblewrap with network namespace isolation is required")
		}
		return path, nil
	default:
		return "", errors.New("no supported process isolation boundary on this platform")
	}
}
