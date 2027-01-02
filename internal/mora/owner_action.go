package mora

import (
	"errors"
	"fmt"
)

// errOwnerVerificationUnavailable is the stable answer of the native desktop
// review when it has no proof from the owner.
var errOwnerVerificationUnavailable = errors.New("ERR_OWNER_VERIFICATION_UNAVAILABLE: no trusted native owner verifier is available")

// errOwnerActionInAgentSession marks an owner action refused because the
// command runs inside a known agent session.
var errOwnerActionInAgentSession = errors.New("ERR_OWNER_ACTION_IN_AGENT_SESSION")

// ownerTerminalAdvice ends every refusal that the owner can solve by moving to
// another terminal.
const ownerTerminalAdvice = "Run the command in your own terminal, outside an agent session."

// ownerAction names the exact authority transition. The rule below reads only
// Kind; a native proof must bind the other fields too.
type ownerAction struct {
	Kind     string
	TargetID string
	Revision string
	Digest   string
}

// ownerActionVerifier is the one place that decides whether an owner action may
// run. A native proof can replace it here without a change to the commands, if it
// keeps two things that the commands take from this rule:
//
//   - It refuses inside a known agent session. rulesRequireTerminal,
//     requireMineTerminal and the change to a looser write policy have no check of
//     their own for that.
//   - It allows "memory.delete", "memory.undo" and "task.write" for an owner in an
//     ordinary terminal. A refusal there falls back to the write policy, and the
//     default policy then stops the owner.
//
// TestReplacementOwnerRuleMustKeepBothBehaviours pins both.
var ownerActionVerifier = refuseOwnerActionInAgentSession

// refuseOwnerActionInAgentSession refuses every owner action while a variable of
// a known agent session is set, and allows it otherwise. The commands that need
// a real terminal and a typed answer check those themselves.
//
// This stops mistakes and agents that follow the rules. It is not proof of a
// person: an agent that removes the variables and uses a pseudo-terminal passes,
// and so does an agent that Mora does not know.
func refuseOwnerActionInAgentSession(action ownerAction) error {
	if key := rulesAgentSession(); key != "" {
		return fmt.Errorf("%w: refusing %s from inside an agent session (%s is set). %s", errOwnerActionInAgentSession, action.Kind, key, ownerTerminalAdvice)
	}
	return nil
}

func requireVerifiedOwnerAction(action ownerAction) error { return ownerActionVerifier(action) }
