package mora

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	mcppkg "github.com/pyranthus-hq/mora/internal/mcp"
	"github.com/pyranthus-hq/mora/internal/memory"
)

// ownerTree records every durable file of a test home that an owner action can
// change: the vault, the config dir (proposals) and the state dir (governance,
// rule approvals). Usage logs and locks are not decisions.
func ownerTree(t *testing.T, cfg Config) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, root := range []string{cfg.VaultDir, cfg.ConfigDir, cfg.StateDir} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil || d.IsDir() || strings.HasSuffix(path, ".lock") || strings.Contains(filepath.Base(path), "usage") {
				return err
			}
			raw, err := os.ReadFile(path)
			files[path] = string(raw)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return files
}

type ownerCommand struct {
	name string
	// setup builds the home and returns the command and what the owner types.
	setup func(t *testing.T) (args []string, typed string)
}

func ownerCommands() []ownerCommand {
	lastEntry := func(t *testing.T) string {
		t.Helper()
		g, err := loadGovernance(mustConfig(t))
		if err != nil || len(g.Entries) == 0 {
			t.Fatalf("no governance entry: %v", err)
		}
		return g.Entries[len(g.Entries)-1].ID
	}
	pair := func(t *testing.T) []string {
		t.Helper()
		cfg := coreBIngestInitCfg(t)
		for _, m := range []memory.MappedMemory{imsgNamedMM("solo", "+14155550123", "Riya Sharma"), gmailNamedMM("t1", "riya@acme.com", "Riya Sharma", "me@x.com")} {
			if err := writeMappedMemory(cfg, m); err != nil {
				t.Fatal(err)
			}
		}
		return []string{"--handle", "+14155550123", "--email", "riya@acme.com"}
	}
	identity := func(prefix []string, decision string) func(*testing.T) ([]string, string) {
		return func(t *testing.T) ([]string, string) {
			flags := pair(t)
			confirm := append(append(append([]string{}, prefix...), "confirm"), append(flags, "--yes")...)
			switch decision {
			case "confirm":
				return confirm, ""
			case "reject":
				return append(append(append([]string{}, prefix...), "reject"), flags...), ""
			}
			run(t, confirm...)
			return append(append([]string{}, prefix...), "undo", lastEntry(t)), ""
		}
	}
	saved := func(args ...string) func(*testing.T) ([]string, string) {
		return func(t *testing.T) ([]string, string) {
			reviewSetup(t)
			return append([]string{"confirm", reviewSaved(t, "Owner table")}, args...), "yes\n"
		}
	}
	held := func(action string) func(*testing.T) ([]string, string) {
		return func(t *testing.T) ([]string, string) {
			reviewSetup(t)
			return []string{"mcp", "proposals", action, reviewHeld(t, "Owner table")}, ""
		}
	}
	rule := func(t *testing.T, approved bool) {
		t.Helper()
		reviewSetup(t)
		stubRulesTerminal(t, "no-sudo")
		run(t, "rules", "add", "--id", "no-sudo", "--match", `^\s*sudo\b`, "--message", "Do not use sudo here.")
		if approved {
			run(t, "rules", "approve", "no-sudo", "--mode", "warn")
		}
	}
	return []ownerCommand{
		{"write --mine", func(t *testing.T) ([]string, string) {
			reviewSetup(t)
			return mineArgs("write", "--mine"), mineYes
		}},
		{"handoff write --mine", func(t *testing.T) ([]string, string) {
			reviewSetup(t)
			return []string{"handoff", "write", "--mine", "--scope", "project:demo", "--title", "T", "--text", "Body"}, "yes\n"
		}},
		{"confirm", saved()},
		{"confirm --mine", saved("--mine")},
		{"review", func(t *testing.T) ([]string, string) {
			reviewSetup(t)
			reviewSaved(t, "Owner table")
			return []string{"review"}, "k\n"
		}},
		{"mcp proposals approve", held("approve")},
		{"mcp proposals reject", held("reject")},
		{"mcp proposals recover --close", func(t *testing.T) ([]string, string) {
			cfg := reviewSetup(t)
			id := reviewHeld(t, "Owner table")
			if err := writeMCPProposalDecision(cfg, &mcpProposalDecision{Version: 1, ProposalID: id, Action: "approve", Status: "attempted",
				MemoryID: "mem_interrupted", ArgumentsSHA256: strings.Repeat("a", 64), AttemptedAt: "2027-01-02T00:00:00Z"}); err != nil {
				t.Fatal(err)
			}
			return []string{"mcp", "proposals", "recover", id, "--close"}, ""
		}},
		{"rules approve", func(t *testing.T) ([]string, string) {
			rule(t, false)
			return []string{"rules", "approve", "no-sudo", "--mode", "warn"}, ""
		}},
		{"rules off", func(t *testing.T) ([]string, string) {
			rule(t, true)
			return []string{"rules", "off", "no-sudo"}, ""
		}},
		{"rules grant", func(t *testing.T) ([]string, string) {
			key, _ := grantTestKey(t, grantTestName)
			rule(t, true)
			return []string{"rules", "grant", "no-sudo", "--to", "team:platform", "--as", grantTestName, "--key", key}, ""
		}},
		{"rules import", func(t *testing.T) ([]string, string) {
			grant, _, signers := grantTestSetup(t)
			reviewSetup(t)
			stubSignersTrusted(t, false)
			return []string{"rules", "import", grant, "--signers", signers, "--scope", "factory:aeth-forge"}, ""
		}},
		{"forget", func(t *testing.T) ([]string, string) {
			cfg := coreBIngestInitCfg(t)
			if err := writeMappedMemory(cfg, imsgMM("solo", "+14155550123")); err != nil {
				t.Fatal(err)
			}
			return []string{"forget", "--chat", "imessage_chat/solo", "--yes"}, ""
		}},
		{"unforget", func(t *testing.T) ([]string, string) {
			coreBIngestInitCfg(t)
			run(t, "forget", "--handle", "+14155550123", "--yes")
			return []string{"unforget", lastEntry(t), "--yes"}, ""
		}},
		{"teach memory", func(t *testing.T) ([]string, string) {
			reviewSetup(t)
			return []string{"teach", "memory", "retract", "--id", minePlain(t), "--yes"}, ""
		}},
		{"teach commitment", func(t *testing.T) ([]string, string) {
			_, c := gate4CommitmentCfg(t)
			return []string{"teach", "commitment", "wrong-direction", "--memory-id", c.OpenedBy.MemoryID, "--commitment-id", c.ID, "--direction", "owed_by_counterparty", "--yes"}, ""
		}},
		{"teach consent", func(t *testing.T) ([]string, string) {
			reviewSetup(t)
			return []string{"teach", "consent", "enable", "--yes"}, ""
		}},
		{"teach undo", func(t *testing.T) ([]string, string) {
			reviewSetup(t)
			run(t, "teach", "memory", "retract", "--id", minePlain(t), "--yes")
			return []string{"teach", "undo", lastEntry(t)}, ""
		}},
		{"teach identity confirm", identity([]string{"teach", "identity"}, "confirm")},
		{"teach identity reject", identity([]string{"teach", "identity"}, "reject")},
		{"teach identity undo", identity([]string{"teach", "identity"}, "undo")},
		{"merge confirm", identity([]string{"merge"}, "confirm")},
		{"merge reject", identity([]string{"merge"}, "reject")},
		{"merge undo", identity([]string{"merge"}, "undo")},
	}
}

// The fixtures pin the terminal rule, so this test reads the one that ships.
func TestShippedOwnerRuleIsTheAgentSessionRule(t *testing.T) {
	clearAgentEnv(t)
	action := ownerAction{Kind: "memory.confirm"}
	if err := requireVerifiedOwnerAction(action); err != nil {
		t.Fatalf("outside an agent session: %v", err)
	}
	t.Setenv("CLAUDECODE", "1")
	if err := requireVerifiedOwnerAction(action); !errors.Is(err, errOwnerActionInAgentSession) {
		t.Fatalf("inside an agent session: %v", err)
	}
}

// Every owner command is refused while any known agent variable is set, before
// it changes a file, and works without them.
func TestOwnerCommandsRefuseInAgentSessionAndWorkOutside(t *testing.T) {
	for _, c := range ownerCommands() {
		t.Run(c.name, func(t *testing.T) {
			args, typed := c.setup(t)
			stubRulesTerminal(t, "no-sudo") // a terminal is not enough in an agent session
			cfg := mustConfig(t)
			before := ownerTree(t, cfg)
			for _, key := range rulesAgentEnv {
				if err := os.Setenv(key, "1"); err != nil {
					t.Fatal(err)
				}
				_, _, err := mineRun(t, strings.NewReader(typed), args...)
				os.Unsetenv(key)
				if !errors.Is(err, errOwnerActionInAgentSession) || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "Run the command in your own terminal, outside an agent session.") {
					t.Fatalf("%s: err = %v", key, err)
				}
				if !sameSnapshot(t, before, ownerTree(t, cfg)) {
					t.Fatalf("%s: a refused command changed a file", key)
				}
			}
			out, errOut, err := mineRun(t, strings.NewReader(typed), args...)
			if err != nil {
				t.Fatalf("outside an agent session: %v\n%s%s", err, out, errOut)
			}
			changed := ownerTree(t, cfg)
			same := len(before) == len(changed)
			for k, v := range before {
				same = same && changed[k] == v
			}
			if same {
				t.Fatalf("the command did nothing: %s%s", out, errOut)
			}
		})
	}
}

// The commands with a terminal check and a typed answer refuse a pipe and a
// wrong answer. The commands that Mora Status calls have no terminal.
func TestOwnerCommandsKeepTheirOwnTerminalCheck(t *testing.T) {
	terminal := map[string]bool{
		"write --mine": true, "handoff write --mine": true, "confirm --mine": true, "review": true,
		"rules approve": true, "rules off": true, "rules grant": true, "rules import": true,
	}
	for _, c := range ownerCommands() {
		t.Run(c.name, func(t *testing.T) {
			args, typed := c.setup(t)
			cfg := mustConfig(t)
			stubRulesTerminal(t, "no-sudo")
			rulesInteractive = func(io.Reader) bool { return false }
			before := ownerTree(t, cfg)
			_, _, err := mineRun(t, strings.NewReader(typed), args...)
			if !terminal[c.name] {
				if err != nil {
					t.Fatalf("without a terminal: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "non-interactive") || !strings.Contains(err.Error(), ownerTerminalAdvice) {
				t.Fatalf("without a terminal: %v", err)
			}
			stubRulesTerminal(t, "wrong")
			_, _, err = mineRun(t, strings.NewReader("no\n"), args...)
			if c.name != "review" && err == nil { // review asks again, then quits at end of input
				t.Fatal("a wrong answer was accepted")
			}
			if !sameSnapshot(t, before, ownerTree(t, cfg)) {
				t.Fatal("a refused command changed a file")
			}
		})
	}
}

// ownerTaskStatus returns the saved status of "owner task", or "".
func ownerTaskStatus(t *testing.T) string {
	t.Helper()
	tasks, err := listTasks(mustConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.Task == "owner task" {
			return task.Status
		}
	}
	return ""
}

// Outside an agent session delete, undo and the task commands work under every
// write policy. Inside one the policy decides, as the two matrix tests in
// owner_action_test.go prove.
func TestOwnerDeletesUndoesAndEditsTasksUnderEveryPolicy(t *testing.T) {
	clearAgentEnv(t)
	for _, policy := range []string{mcppkg.WritePolicyTentative, mcpWritePolicyPropose, mcpWritePolicyReadonly, mcpWritePolicyOpen} {
		t.Run(policy, func(t *testing.T) {
			cfg := reviewSetup(t)
			undo, del := reviewSaved(t, "Undo me"), minePlain(t)
			cfg.MCPWritePolicy = policy
			if err := writeConfig(cfg); err != nil {
				t.Fatal(err)
			}
			run(t, "undo", undo)
			run(t, "delete", del, "--yes")
			for _, id := range []string{undo, del} {
				if _, err := findMemory(cfg, id); err == nil {
					t.Fatalf("%s is still in the vault", id)
				}
			}
			run(t, "tasks", "add", "owner task")
			if got := ownerTaskStatus(t); got == "" || got == "done" {
				t.Fatalf("status after tasks add = %q", got)
			}
			run(t, "tasks", "done", "owner task")
			if err := os.WriteFile(filepath.Join(cfg.VaultDir, "priority-map.md"), []byte("## P0\n1. **Synced priority**\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			run(t, "tasks", "sync", "--write")
			if live, err := os.ReadFile(filepath.Join(cfg.VaultDir, "live-tasks.md")); err != nil || !strings.Contains(string(live), "Synced priority") {
				t.Fatalf("tasks sync --write saved nothing: %v\n%s", err, live)
			}
			if got := ownerTaskStatus(t); got != "done" {
				t.Fatalf("status after tasks done = %q", got)
			}
		})
	}
}

// An MCP server often starts without an agent variable, so the owner rule would
// allow it. No tool may reach that rule or decide anything for the owner.
func TestNoMCPToolGetsOwnerPower(t *testing.T) {
	for _, policy := range []string{mcppkg.WritePolicyTentative, mcpWritePolicyPropose, mcpWritePolicyReadonly} {
		t.Run(policy, func(t *testing.T) {
			cfg := reviewSetup(t)
			clearAgentEnv(t)
			saved, held := reviewSaved(t, "Waits for the owner"), reviewHeld(t, "Held for the owner")
			cfg.MCPWritePolicy = policy
			if err := writeConfig(cfg); err != nil {
				t.Fatal(err)
			}
			ownerActionVerifier = func(a ownerAction) error {
				t.Errorf("an MCP call asked for owner action %s", a.Kind)
				return nil
			}
			governance, err := loadGovernance(cfg)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range mcpToolNames() {
				for _, id := range []string{saved, held} {
					args := map[string]any{"id": id, "query": "owner", "name": "owner", "title": "t", "text": "b", "type": "fact",
						"scope": "project:demo", "confirm": true, "approve": true, "yes": true, "mine": true, "force": true}
					_, err := callMCPTool(testCtx(t), name, args)
					if name == "delete_memory" && err == nil {
						t.Errorf("delete_memory ran under %s", policy)
					}
				}
			}
			for _, name := range []string{"confirm", "confirm_memory", "approve", "approve_proposal", "review", "undo", "forget", "teach", "merge", "rules_grant", "grant"} {
				if _, err := callMCPTool(testCtx(t), name, map[string]any{"id": saved}); err == nil {
					t.Errorf("MCP tool %q exists", name)
				}
			}
			if !reviewTentative(t, cfg, saved) {
				t.Error("an MCP call confirmed a note")
			}
			if d, err := readMCPProposalDecision(cfg, held); err != nil || d != nil {
				t.Errorf("an MCP call decided a held note: %v, %v", d, err)
			}
			if after, err := loadGovernance(cfg); err != nil || len(after.Entries) != len(governance.Entries) {
				t.Errorf("an MCP call changed governance: %v", err)
			}
		})
	}
}

// The policy decides what an agent session may do, so a session cannot widen it.
// The same policy or a stricter one is allowed: an agent-run setup needs that.
func TestAgentSessionCannotLoosenTheWritePolicy(t *testing.T) {
	order := []string{mcpWritePolicyReadonly, mcpWritePolicyPropose, mcppkg.WritePolicyTentative, mcpWritePolicyOpen}
	for from, current := range append(order, "") { // "" is a config with no policy line
		rank := from
		if current == "" {
			rank = 2 // the shipped default is tentative
		}
		for to, next := range order {
			t.Run(current+" to "+next, func(t *testing.T) {
				cfg := reviewSetup(t)
				cfg.MCPWritePolicy = current
				if err := writeConfig(cfg); err != nil {
					t.Fatal(err)
				}
				t.Setenv("CODEX_THREAD_ID", "1")
				_, _, err := mineRun(t, strings.NewReader(""), "config", "mcp-write-policy", next)
				if to <= rank {
					if got := mustConfig(t).MCPWritePolicy; err != nil || got != next {
						t.Fatalf("a policy that is not looser: saved %q, err %v", got, err)
					}
					return
				}
				if !errors.Is(err, errOwnerActionInAgentSession) || strings.Contains(err.Error(), "mcp-write-policy") {
					t.Fatalf("err = %v", err)
				}
				if got := mustConfig(t).MCPWritePolicy; got != current {
					t.Fatalf("a refused change saved %q", got)
				}
				clearAgentEnv(t)
				run(t, "config", "mcp-write-policy", next)
				if got := mustConfig(t).MCPWritePolicy; got != next {
					t.Fatalf("the owner's change saved %q", got)
				}
			})
		}
	}
}

// A profile has its own write policy, so `agents update` is a second way in.
func TestAgentSessionCannotLoosenAnAgentProfile(t *testing.T) {
	reviewSetup(t)
	run(t, "agents", "add", "helper", "--read-scopes", "global", "--write", "propose")
	write := func() string {
		t.Helper()
		s, err := loadAgentsStore(mustConfig(t))
		if err != nil || len(s.Profiles) != 1 {
			t.Fatalf("profiles: %v, %v", s.Profiles, err)
		}
		return s.Profiles[0].Write
	}
	t.Setenv("CLAUDECODE", "1")
	_, _, err := mineRun(t, strings.NewReader(""), "agents", "update", "helper", "--write", "open")
	if !errors.Is(err, errOwnerActionInAgentSession) || write() != "propose" {
		t.Fatalf("looser profile: saved %q, err %v", write(), err)
	}
	run(t, "agents", "update", "helper", "--write", "readonly")
	if _, _, err := mineRun(t, strings.NewReader(""), "agents", "update", "helper", "--write", "propose"); !errors.Is(err, errOwnerActionInAgentSession) {
		t.Fatalf("back to propose: %v", err)
	}
	run(t, "agents", "update", "helper", "--read-scopes", "global,personal") // not the write policy
	clearAgentEnv(t)
	run(t, "agents", "update", "helper", "--write", "open")
	if write() != "open" {
		t.Fatalf("the owner's change saved %q", write())
	}
}

// shippedOwnerRule is the rule of the binary, read before any fixture pins one.
var shippedOwnerRule = ownerActionVerifier

// The commands take two things from the one rule, so a replacement must keep
// both. This runs the commands on the rule that ships, not on a pinned one.
func TestReplacementOwnerRuleMustKeepBothBehaviours(t *testing.T) {
	t.Run("an agent session is refused", func(t *testing.T) {
		for _, c := range ownerCommands() {
			args, typed := c.setup(t)
			stubRulesTerminal(t, "no-sudo")
			ownerActionVerifier = shippedOwnerRule // after the fixtures, which pin a rule
			t.Setenv("CLAUDECODE", "1")
			if _, _, err := mineRun(t, strings.NewReader(typed), args...); !errors.Is(err, errOwnerActionInAgentSession) {
				t.Errorf("%s inside an agent session: %v", c.name, err)
			}
			clearAgentEnv(t)
		}
	})
	t.Run("the owner can delete, undo and edit tasks", func(t *testing.T) {
		clearAgentEnv(t)
		reviewSetup(t) // the default policy, which does not authorize these by itself
		ownerActionVerifier = shippedOwnerRule
		run(t, "undo", reviewSaved(t, "Undo me"))
		run(t, "delete", minePlain(t), "--yes")
		run(t, "tasks", "add", "owner task")
		run(t, "tasks", "done", "owner task")
	})
}
