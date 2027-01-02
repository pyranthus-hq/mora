package mora

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/pyranthus-hq/mora/internal/atomicio"
	"github.com/pyranthus-hq/mora/internal/leasefile"
)

//go:embed setup-agent-instructions.md
var setupAgentInstructions string

const setupInstructionsBegin = "<!-- BEGIN MORA SETUP INSTRUCTIONS -->"
const setupInstructionsEnd = "<!-- END MORA SETUP INSTRUCTIONS -->"

func setupInstructionsBlock() []byte {
	return []byte(setupInstructionsBegin + "\n" + setupAgentInstructions + setupInstructionsEnd + "\n")
}

func cmdSetupAgentInstructions(ctx context.Context, args []string, stdout io.Writer, stdin io.Reader) error {
	const usage = "usage: mora setup agent-instructions install|remove CLAUDE.md|AGENTS.md"
	if len(args) != 2 || (args[0] != "install" && args[0] != "remove") ||
		(args[1] != "CLAUDE.md" && args[1] != "AGENTS.md") {
		return errors.New(usage)
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if rulesAgentSession() != "" || !rulesInteractive(stdin) {
		return errors.New("run this command in your own interactive terminal to approve the change")
	}
	path := filepath.Join(dir, args[1])
	if args[0] == "install" {
		fmt.Fprint(stdout, setupAgentInstructions)
	}
	fmt.Fprintf(stdout, "%s Mora instructions in %s? [y/N] ", args[0], path)
	in := bufio.NewReader(stdin)
	if !setupInstructionsYes(in) {
		fmt.Fprintln(stdout, "No changes.")
		return nil
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	lock := filepath.Join(cfg.StateDir, "setup-instructions", projectRuleSHA256([]byte(path))+".lock")
	return leasefile.WithGuard(lock, func() error {
		changed, err := updateSetupInstructions(path, args[0] == "install", func(current []byte) bool {
			fmt.Fprintf(stdout, "The installed text differs from this version:\n%s\nContinue? [y/N] ", reviewShowText(string(current)))
			return setupInstructionsYes(in)
		})
		if err != nil {
			return err
		}
		if changed {
			fmt.Fprintln(stdout, "Updated", path)
		} else {
			fmt.Fprintln(stdout, "Already up to date:", path)
		}
		return nil
	})
}

func setupInstructionsYes(in *bufio.Reader) bool {
	line, err := in.ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return err == nil && (line == "yes" || line == "y")
}

func updateSetupInstructions(path string, install bool, approveChanged func([]byte) bool) (bool, error) {
	mode := os.FileMode(0o644)
	var before []byte
	if regular, err := projectRuleRegularFile(path); !errors.Is(err, os.ErrNotExist) {
		if err != nil || !regular {
			return false, fmt.Errorf("refusing unsafe instruction file %s", path)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return false, err
		}
		mode = info.Mode().Perm()
		before, err = os.ReadFile(path)
		if err != nil {
			return false, err
		}
	}

	block := setupInstructionsBlock()
	begin, endMarker := []byte(setupInstructionsBegin), []byte(setupInstructionsEnd)
	start, end := bytes.Index(before, begin), bytes.Index(before, endMarker)
	var after []byte
	if start >= 0 || end >= 0 {
		if start < 0 || end < start || bytes.Count(before, begin) != 1 || bytes.Count(before, endMarker) != 1 {
			return false, fmt.Errorf("%s contains ambiguous Mora instruction markers", path)
		}
		if (start > 0 && before[start-1] != '\n') || before[end-1] != '\n' {
			return false, fmt.Errorf("%s contains inline Mora instruction markers", path)
		}
		end += len(endMarker)
		if end < len(before) && !bytes.HasPrefix(before[end:], []byte("\n")) && !bytes.HasPrefix(before[end:], []byte("\r\n")) {
			return false, fmt.Errorf("%s contains inline Mora instruction markers", path)
		}
		if bytes.HasPrefix(before[end:], []byte("\r\n")) {
			end += 2
		} else if bytes.HasPrefix(before[end:], []byte("\n")) {
			end++
		}
		existing := before[start:end]
		if bytes.Equal(existing, block) {
			if install {
				return false, nil
			}
		} else {
			if approveChanged == nil || !approveChanged(existing) {
				return false, nil
			}
			current, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(current, before) {
				return false, fmt.Errorf("%s changed during confirmation", path)
			}
		}
		if !install {
			block = nil
			if bytes.HasSuffix(before[:start], []byte("\n\n")) {
				start -= 2 // The separator added when appending to existing text.
			}
		}
		after = append(append(bytes.Clone(before[:start]), block...), before[end:]...)
	} else {
		if !install || bytes.Contains(before, []byte(setupAgentInstructions)) {
			return false, nil
		}
		after = bytes.Clone(before)
		if len(after) > 0 {
			after = append(after, '\n', '\n')
		}
		after = append(after, block...)
	}
	err := atomicio.Write(path, after, mode)
	return err == nil, err
}
