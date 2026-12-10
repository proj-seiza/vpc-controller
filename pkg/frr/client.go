// Package frr drives FRR from two sides:
//
//   - FileConfig installs configuration by writing the integrated frr.conf and
//     making the daemons reload it. This is the only configuration path: the
//     file is the source of truth.
//   - Client runs operational ("show") commands through vtysh. It is used for
//     status reporting and never changes the configuration.
package frr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// DefaultTimeout bounds a single vtysh invocation.
const DefaultTimeout = 30 * time.Second

// waitDelay bounds how long Wait keeps waiting for the output pipes after the
// vtysh process is gone. Without it a killed vtysh that left a child holding
// the pipe would block the caller far past its deadline.
const waitDelay = 2 * time.Second

// Client runs vtysh commands and returns their output.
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
	return append(out, "VTYSH_PAGER=cat", "TERM=dumb")
}

// Query runs one operational command and returns its stdout.
func (c *Client) Query(ctx context.Context, command string) (string, error) {
	return c.Run(ctx, "-c", command)
}

// Run executes vtysh with the given arguments and returns its stdout. It is the
// escape hatch for commands that need several -c flags.
func (c *Client) Run(ctx context.Context, args ...string) (string, error) {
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
