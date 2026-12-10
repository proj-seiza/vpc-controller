// Package frr drives FRR through vtysh.
//
// Configuration is pushed through the same pipe vtysh uses for its own input:
// the command list is written to the stdin of a vtysh process and executed in
// order, which is how "copy running-config" and frr-reload feed FRR. The batch
// goes in through one pipe so that a whole reconcile is a single round trip to
// the daemons and either fully lands or visibly reports the rejected lines.
//
// Operational commands ("show ...") are run with vtysh -c, which gives the
// command its own clean stdout instead of an interleaved stream.
package frr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// DefaultTimeout bounds a single vtysh invocation.
const DefaultTimeout = 30 * time.Second

// waitDelay bounds how long Wait keeps waiting for the output pipes after the
// vtysh process is gone. Without it a killed vtysh that left a child holding
// the pipe would block the reconcile far past its deadline.
const waitDelay = 2 * time.Second

// Client applies configuration and runs operational commands through vtysh.
type Client struct {
	// Binary is the vtysh executable. It defaults to "vtysh".
	Binary string

	// Args are extra global arguments placed before any -c, for example
	// []string{"-N", "pathspace"} for a non default FRR pathspace.
	Args []string

	// Env replaces the process environment when non nil.
	Env []string

	// Timeout bounds a single invocation. It defaults to DefaultTimeout.
	Timeout time.Duration

	// DryRun records commands instead of executing them.
	DryRun bool

	recorded []string
}

// New returns a Client that runs the vtysh found in PATH.
func New() *Client { return &Client{} }

func (c *Client) binary() string {
	if c.Binary != "" {
		return c.Binary
	}
	return "vtysh"
}

func (c *Client) timeout() time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return DefaultTimeout
}

func (c *Client) environ() []string {
	env := c.Env
	if env == nil {
		env = os.Environ()
	}
	// A pipe is not a terminal. Make sure a pager can never be started and
	// that no terminal capability makes vtysh behave differently.
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "VTYSH_PAGER=") || strings.HasPrefix(kv, "TERM=") {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, "VTYSH_PAGER=cat", "TERM=dumb")
	return out
}

// Recorded returns the commands accepted in DryRun mode.
func (c *Client) Recorded() []string { return append([]string(nil), c.recorded...) }

// Apply enters configuration mode, runs commands in order and leaves it.
//
// Every command is a plain configuration line, for example
// "router bgp 65000" or "vxlan flushes disable". Lines starting with '#' and
// blank lines are ignored, which lets callers document a generated script.
func (c *Client) Apply(ctx context.Context, commands []string) error {
	lines := make([]string, 0, len(commands)+2)
	for _, cmd := range commands {
		cmd = strings.TrimSpace(cmd)
		if cmd == "" || strings.HasPrefix(cmd, "#") {
			continue
		}
		lines = append(lines, cmd)
	}
	if len(lines) == 0 {
		return nil
	}
	if c.DryRun {
		c.recorded = append(c.recorded, lines...)
		return nil
	}

	script := "configure terminal\n" + strings.Join(lines, "\n") + "\nend\n"
	out, err := c.pipe(ctx, script)
	if err != nil {
		return err
	}
	if rejected := rejectedLines(out); len(rejected) > 0 {
		return &CommandError{
			Output:   out,
			Rejected: rejected,
		}
	}
	return nil
}

// Query runs one operational command and returns its stdout.
func (c *Client) Query(ctx context.Context, command string) (string, error) {
	if c.DryRun {
		c.recorded = append(c.recorded, command)
		return "", nil
	}
	return c.Run(ctx, "-c", command)
}

// Run executes vtysh with the given arguments and returns its stdout. It is the
// escape hatch for commands that need several -c flags.
func (c *Client) Run(ctx context.Context, args ...string) (string, error) {
	if c.DryRun {
		c.recorded = append(c.recorded, strings.Join(args, " "))
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()

	full := append(append([]string{}, c.Args...), args...)
	cmd := exec.CommandContext(ctx, c.binary(), full...)
	cmd.Env = c.environ()
	cmd.WaitDelay = waitDelay

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return stdout.String(), fmt.Errorf("vtysh %s: timed out after %s", strings.Join(full, " "), c.timeout())
		}
		return stdout.String(), fmt.Errorf("vtysh %s: %w: %s", strings.Join(full, " "), err, msg)
	}
	return stdout.String(), nil
}

// pipe writes script to the stdin of vtysh and returns what it wrote back.
func (c *Client) pipe(ctx context.Context, script string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout())
	defer cancel()

	cmd := exec.CommandContext(ctx, c.binary(), c.Args...)
	cmd.Stdin = strings.NewReader(script)
	cmd.Env = c.environ()
	cmd.WaitDelay = waitDelay

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return stdout.String(), fmt.Errorf("vtysh (pipe): timed out after %s", c.timeout())
		}
		return stdout.String(), fmt.Errorf("vtysh (pipe): %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

// CommandError reports that FRR rejected one or more configuration lines.
type CommandError struct {
	// Rejected holds the lines FRR complained about, without the leading '%'.
	Rejected []string
	// Output is the complete vtysh output, for context.
	Output string
}

func (e *CommandError) Error() string {
	return fmt.Sprintf("frr rejected %d command(s): %s", len(e.Rejected), strings.Join(e.Rejected, " | "))
}

// rejectedLines extracts the lines FRR prefixed with '%', which is how it
// reports an unknown or failed command.
func rejectedLines(out string) []string {
	var rejected []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// When a script is fed through the pipe FRR may prefix the complaint
		// with the line number it came from.
		line = lineNumberPrefix.ReplaceAllString(line, "")
		if !strings.HasPrefix(line, "%") {
			continue
		}
		// FRR 10 (mgmtd) reports an idempotent re-apply as
		//
		//   % Configuration applied with notes:
		//   No changes found to be committed!
		//
		// which is a success, not a rejection.
		if appliedWithNotes.MatchString(line) {
			continue
		}
		rejected = append(rejected, strings.TrimSpace(strings.TrimPrefix(line, "%")))
	}
	return rejected
}

var (
	lineNumberPrefix = regexp.MustCompile(`^line \d+:\s*`)
	appliedWithNotes = regexp.MustCompile(`(?i)^%?\s*Configuration applied with notes`)
)
