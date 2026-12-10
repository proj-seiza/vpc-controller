package frr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The configuration of a node is installed as a file instead of being pushed
// into vtysh command by command.
//
// The generated frr.conf is the source of truth: FRR reads it at startup. For
// the running daemons to pick it up the file has to be loaded, which is what
// "vtysh -f" does (the same mechanism as "copy running-config"). Loading a file
// keeps the sessions up, unlike restarting the daemons, and does not depend on
// a working supervisor.
//
// Callers that prefer to apply the file themselves (restarting FRR, restarting
// the node, a configuration management run) use ReloadNone.

const (
	// DefaultConfigPath is where FRR reads the integrated configuration.
	DefaultConfigPath = "/etc/frr/frr.conf"

	// DefaultReloadTimeout bounds the wait for the daemons to come back.
	DefaultReloadTimeout = 20 * time.Second
)

// ReloadPolicy says how the running daemons are made to read the new file.
type ReloadPolicy string

const (
	// ReloadVtysh loads the written file into the running daemons with
	// "vtysh -f". This is the default: the file stays the source of truth and
	// the running sessions are not interrupted.
	ReloadVtysh ReloadPolicy = "vtysh"

	// ReloadCommand runs Command, for example "systemctl restart frr" or
	// "docker restart <node>".
	ReloadCommand ReloadPolicy = "command"

	// ReloadNone only writes the file. The configuration takes effect when
	// FRR is restarted by whoever owns the node.
	ReloadNone ReloadPolicy = "none"
)

// FileConfig installs FRR configuration by writing the integrated frr.conf.
type FileConfig struct {
	// Path is the configuration file. It defaults to DefaultConfigPath.
	Path string

	// Vtysh is the vtysh binary used by ReloadVtysh. It defaults to "vtysh".
	Vtysh string

	// Reload selects how the daemons pick the file up. It defaults to
	// ReloadVtysh.
	Reload ReloadPolicy

	// Command is the argv run when Reload is ReloadCommand.
	Command []string

	// Timeout bounds the wait for the daemons to restart. It defaults to
	// DefaultReloadTimeout.
	Timeout time.Duration

	// Log receives progress records. It may be nil.
	Log *slog.Logger
}

// Apply writes the configuration and makes the running daemons use it.
func (f *FileConfig) Apply(ctx context.Context, node string, config []byte) error {
	path := f.Path
	if path == "" {
		path = DefaultConfigPath
	}
	if err := writeFileAtomic(path, config); err != nil {
		return err
	}
	f.log().Info("wrote frr configuration", "node", node, "path", path, "bytes", len(config))

	switch f.reload() {
	case ReloadNone:
		return nil
	case ReloadCommand:
		return f.runCommand(ctx)
	default:
		return f.applyWithVtysh(ctx, path)
	}
}

func (f *FileConfig) reload() ReloadPolicy {
	if f.Reload == "" {
		return ReloadVtysh
	}
	return f.Reload
}

func (f *FileConfig) timeout() time.Duration {
	if f.Timeout > 0 {
		return f.Timeout
	}
	return DefaultReloadTimeout
}

func (f *FileConfig) vtysh() string {
	if f.Vtysh != "" {
		return f.Vtysh
	}
	return "vtysh"
}

func (f *FileConfig) log() *slog.Logger {
	if f.Log == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return f.Log
}

// writeFileAtomic replaces path with content without ever leaving a half
// written file behind: the data goes to a temporary file in the same directory
// which is then renamed over the target.
func writeFileAtomic(path string, content []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".frr.conf-*")
	if err != nil {
		return fmt.Errorf("create temporary file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return fmt.Errorf("write %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmpName, err)
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		return fmt.Errorf("chmod %s: %w", tmpName, err)
	}
	// FRR drops privileges to the frr user; the file has to stay readable for
	// it. Best effort: a non root caller cannot change the owner.
	chownToFRR(tmpName)

	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("install %s: %w", path, err)
	}
	return nil
}

func chownToFRR(path string) {
	u, err := user.Lookup("frr")
	if err != nil {
		return
	}
	uid, err := strconv.Atoi(u.Uid)
	if err != nil {
		return
	}
	gid, err := strconv.Atoi(u.Gid)
	if err != nil {
		return
	}
	_ = os.Chown(path, uid, gid)
}

// applyWithVtysh loads the written file into the running daemons.
func (f *FileConfig) applyWithVtysh(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, f.timeout())
	defer cancel()

	cmd := exec.CommandContext(ctx, f.vtysh(), "-f", path)
	cmd.Env = vtyshEnv()
	cmd.WaitDelay = 2 * time.Second

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	out := stdout.String()
	if runErr != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("vtysh -f %s: timed out after %s", path, f.timeout())
		}
		return fmt.Errorf("vtysh -f %s: %w: %s", path, runErr, strings.TrimSpace(stderr.String()))
	}
	if rejected := rejectedLines(out); len(rejected) > 0 {
		return &CommandError{Rejected: rejected, Output: out}
	}
	f.log().Info("loaded frr configuration", "path", path)
	return nil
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
		// When a file is loaded FRR may prefix the complaint with the line
		// number it came from.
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

// vtyshEnv is the environment for a non interactive vtysh: no pager, no
// terminal capability, so the output is plain text.
func vtyshEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "VTYSH_PAGER=") || strings.HasPrefix(kv, "TERM=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "VTYSH_PAGER=cat", "TERM=dumb")
}

func (f *FileConfig) runCommand(ctx context.Context) error {
	if len(f.Command) == 0 {
		return errors.New("reload policy is \"command\" but no command is configured")
	}
	ctx, cancel := context.WithTimeout(ctx, f.timeout())
	defer cancel()
	cmd := exec.CommandContext(ctx, f.Command[0], f.Command[1:]...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("reload command %q: %w: %s", strings.Join(f.Command, " "), err, out)
	}
	return nil
}
