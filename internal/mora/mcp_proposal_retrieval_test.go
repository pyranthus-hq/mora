package mora

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const (
	proposalRetrievalScope = "project:proposal-retrieval"
	rejectedMarker         = "discardedopalfinch"
	approvedMarker         = "approvedambertern"
)

func TestMCPProposalRetrieval(t *testing.T) {
	t.Run("AC-001.1: rejected proposal leaves the vault and queue empty of its marker", func(t *testing.T) {
		cfg, id := rejectRetrievalProposal(t)
		list := run(t, "mcp", "proposals", "list")
		if strings.Contains(list, id) || strings.Contains(list, rejectedMarker) {
			t.Fatalf("rejected proposal remains listed: %s", list)
		}
		files, err := allMemoryFiles(cfg)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range files {
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(body, []byte(rejectedMarker)) {
				t.Errorf("rejected proposal found in vault memory %s", path)
			}
		}
	})

	t.Run("AC-001.2: search and context exclude rejected content in both scopes", func(t *testing.T) {
		rejectRetrievalProposal(t)
		for _, tool := range []string{"search_memory", "context_memory"} {
			for _, scope := range []string{proposalRetrievalScope, ""} {
				result := queryProposalRetrieval(t, tool, rejectedMarker, scope)
				body, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(body, []byte(rejectedMarker)) {
					t.Errorf("%s scope %q returned rejected content: %s", tool, scope, body)
				}
			}
		}
	})

	t.Run("AC-001.3: scoped context retrieves a second proposal after approval", func(t *testing.T) {
		rejectRetrievalProposal(t)
		id := stageRetrievalProposal(t, approvedMarker)
		run(t, "mcp", "proposals", "approve", id)
		result := queryProposalRetrieval(t, "context_memory", approvedMarker, proposalRetrievalScope)
		obj, ok := result.(map[string]any)
		if !ok {
			t.Fatalf("context_memory result = %T, want object", result)
		}
		text, _ := obj["context"].(string)
		if !strings.Contains(text, approvedMarker) || strings.Contains(text, rejectedMarker) {
			t.Fatalf("scoped context should contain the approved marker and exclude the rejected marker: %s", text)
		}
	})
}

func rejectRetrievalProposal(t *testing.T) (Config, string) {
	t.Helper()
	clearAgentEnv(t)
	withTestVerifiedOwnerAction(t)
	cfg := coreBIngestInitCfg(t)
	run(t, "config", "mcp-write-policy", "propose")
	id := stageRetrievalProposal(t, rejectedMarker)
	if list := run(t, "mcp", "proposals", "list"); !strings.Contains(list, id) || !strings.Contains(list, rejectedMarker) {
		t.Fatalf("proposal was never listed: %s", list)
	}

	// Leave the durable rejection and the pending file in place, as a failed
	// cleanup would. The next CLI invocation must finish the rejection.
	oldRemove := removeDecidedMCPProposal
	removeDecidedMCPProposal = func(string) error { return os.ErrPermission }
	var out bytes.Buffer
	args := []string{"mcp", "proposals", "reject", id}
	err := Run(testCtx(t), args, &out, &out, strings.NewReader(""))
	removeDecidedMCPProposal = oldRemove
	if err == nil || !strings.Contains(err.Error(), "cleanup failed") {
		t.Fatalf("expected pending file cleanup to fail, got %v\n%s", err, &out)
	}
	run(t, args...)
	return cfg, id
}

func stageRetrievalProposal(t *testing.T, marker string) string {
	t.Helper()
	result, err := callMCPTool(testCtx(t), "write_memory", map[string]any{
		"scope": proposalRetrievalScope,
		"type":  "fact",
		"title": "Proposal marker " + marker,
		"text":  "The marker for this proposal is " + marker + ".",
	})
	if err != nil {
		t.Fatal(err)
	}
	obj, _ := result.(map[string]any)
	proposal, _ := obj["proposal"].(map[string]any)
	id, _ := proposal["id"].(string)
	if id == "" || proposal["status"] != "pending" {
		t.Fatalf("expected a held proposal, got %#v", result)
	}
	return id
}

func queryProposalRetrieval(t *testing.T, tool, marker, scope string) any {
	t.Helper()
	args := map[string]any{"query": marker}
	if scope != "" {
		args["scope"] = scope
	}
	result, err := callMCPTool(testCtx(t), tool, args)
	if err != nil {
		t.Fatalf("%s scope %q: %v", tool, scope, err)
	}
	return result
}
