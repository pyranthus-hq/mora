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

const (
	setupInstructionsBegin = "<!-- BEGIN MORA SETUP INSTRUCTIONS -->"
	setupInstructionsEnd   = "<!-- END MORA SETUP INSTRUCTIONS -->"
)

func setupInstructionsBlock() []byte {
	return []byte("\n\n" + setupInstructionsBegin + "\n" + setupAgentInstructions + setupInstructionsEnd + "\n")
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
	answer, err := bufio.NewReader(stdin).ReadString('\n')
	if answer = strings.ToLower(strings.TrimSpace(answer)); err != nil || (answer != "yes" && answer != "y") {
		fmt.Fprintln(stdout, "No changes.")
		return nil
	}
	cfg, err := loadConfigFor(ctx)
	if err != nil {
		return err
	}
	lock := filepath.Join(cfg.StateDir, "setup-instructions", projectRuleSHA256([]byte(path))+".lock")
	return leasefile.WithGuard(lock, func() error {
		changed, err := updateSetupInstructions(path, args[0] == "install")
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

func updateSetupInstructions(path string, install bool) (bool, error) {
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
	var after []byte
	if bytes.Contains(before, []byte(setupInstructionsBegin)) || bytes.Contains(before, []byte(setupInstructionsEnd)) {
		if bytes.Count(before, block) != 1 || bytes.Count(before, []byte(setupInstructionsBegin)) != 1 ||
			bytes.Count(before, []byte(setupInstructionsEnd)) != 1 {
			return false, fmt.Errorf("%s contains a changed or ambiguous Mora block; inspect it before editing", path)
		}
		if install {
			return false, nil
		}
		after = bytes.Replace(before, block, nil, 1)
	} else {
		if !install || bytes.Contains(before, []byte(setupAgentInstructions)) {
			return false, nil
		}
		after = append(bytes.Clone(before), block...)
	}
	if err := atomicio.Write(path, after, mode); err != nil {
		return false, err
	}
	return true, nil
}
