// Package backup ties the store, transport, driver, and git layers together to
// back up one or many devices.
package backup

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/athenanetworks/rusted/internal/driver"
	"github.com/athenanetworks/rusted/internal/gitstore"
	"github.com/athenanetworks/rusted/internal/store"
	"github.com/athenanetworks/rusted/internal/transport"
)

// Engine performs backups using the given store and git backend.
type Engine struct {
	Store     *store.Store
	Git       *gitstore.Store
	Transport string        // transport name, default "ssh"
	Timeout   time.Duration // per-device connect timeout
	// CmdTimeout and IdleTimeout override the device's own values for one run,
	// so a slow device can be retried without changing its stored settings
	// ('backup run --cmd-timeout 3m'). Zero = use the device's value.
	CmdTimeout  time.Duration
	IdleTimeout time.Duration
	Log         io.Writer // verbose progress output (nil = silent)
	Debug       io.Writer // device I/O trace for backups (nil = silent; set by --debug)
}

// New builds an Engine with sensible defaults.
func New(st *store.Store, gs *gitstore.Store) *Engine {
	return &Engine{Store: st, Git: gs, Transport: "ssh", Timeout: 30 * time.Second}
}

// logf writes a progress line to Log, if set.
func (e *Engine) logf(format string, args ...any) {
	if e.Log != nil {
		fmt.Fprintf(e.Log, format, args...)
	}
}

// Result is the outcome of backing up a single device.
type Result struct {
	Device  string `json:"device"`
	Status  string `json:"status"` // "success", "unchanged", "failed"
	Message string `json:"message"`
	Commit  string `json:"commit"`
	Bytes   int    `json:"bytes"`
}

// MaxExecuteOutput caps the output ExecuteDevice keeps from one command.
const MaxExecuteOutput = 32 << 10

// ExecuteResult is the bounded result of one ad-hoc command run on a device.
type ExecuteResult struct {
	Device     string `json:"device"`
	Status     string `json:"status"` // "success", "failed"
	Output     string `json:"output"`
	Error      string `json:"error,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

// ExecuteDevice runs one non-interactive command on a device over an ssh-exec
// channel, whatever transport its backups use. ctx bounds the whole call,
// connect included. Nothing is recorded as a backup run or committed.
func (e *Engine) ExecuteDevice(ctx context.Context, name, command string) (*ExecuteResult, error) {
	dev, err := e.Store.GetDevice(name)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	res := &ExecuteResult{Device: dev.Name}
	finish := func(out string, err error) (*ExecuteResult, error) {
		res.Status, res.Output = "success", out
		if err != nil {
			res.Status, res.Error = "failed", err.Error()
		}
		res.DurationMS = time.Since(started).Milliseconds()
		return res, nil
	}

	if dev.Credential == nil {
		return finish("", fmt.Errorf("device has no credential"))
	}
	tr, err := transport.Get("ssh-exec")
	if err != nil {
		return finish("", err)
	}
	sess, err := tr.Dial(ctx, transport.Target{
		Name: dev.Name, Host: dev.Host, Port: dev.Port,
		Username: dev.Credential.Username, Password: dev.Credential.Password,
		PrivateKey: []byte(dev.Credential.PrivateKey), Enable: dev.Credential.Enable,
		Timeout: e.Timeout,
	})
	if err != nil {
		return finish("", fmt.Errorf("connect: %w", err))
	}
	defer sess.Close()
	ex, ok := sess.(transport.Executor)
	if !ok {
		return finish("", fmt.Errorf("transport %s cannot run ad-hoc commands", tr.Name()))
	}
	return finish(ex.Exec(ctx, command, MaxExecuteOutput))
}

// BackupDevice backs up one device by name and records the run.
func (e *Engine) BackupDevice(ctx context.Context, name string) (*Result, error) {
	dev, err := e.Store.GetDevice(name)
	if err != nil {
		return nil, err
	}
	return e.backup(ctx, dev), nil
}

// BackupAll backs up every enabled device, returning one Result per device.
func (e *Engine) BackupAll(ctx context.Context) ([]*Result, error) {
	devs, err := e.Store.ListDevices()
	if err != nil {
		return nil, err
	}
	var results []*Result
	for _, d := range devs {
		if !d.Enabled {
			continue
		}
		full, err := e.Store.GetDevice(d.Name) // re-fetch to populate credential
		if err != nil {
			results = append(results, &Result{Device: d.Name, Status: "failed", Message: err.Error()})
			continue
		}
		results = append(results, e.backup(ctx, full))
	}
	return results, nil
}

func (e *Engine) backup(ctx context.Context, dev *store.Device) *Result {
	started := time.Now()
	res := &Result{Device: dev.Name}
	e.logf("=== %s [%s:%s] ===\n", dev.Name, dev.Host, dev.Driver)

	finish := func(status, msg, commit string, n int) *Result {
		res.Status, res.Message, res.Commit, res.Bytes = status, msg, commit, n
		_ = e.Store.RecordRun(&store.BackupRun{
			DeviceID:   dev.ID,
			StartedAt:  started,
			FinishedAt: time.Now(),
			Status:     status,
			Message:    msg,
			Bytes:      n,
			Commit:     commit,
		})
		return res
	}

	drv, known := driver.Get(dev.Driver)
	if !known {
		// Not fatal: generic driver is used, but note it.
		res.Message = fmt.Sprintf("unknown driver %q, used generic", dev.Driver)
	}
	raw, err := e.capture(ctx, dev, drv)
	if err != nil {
		// capture returns what it collected before failing (an error from
		// SendCommand carries it too): put the device's own answer, when it
		// gave one, next to the failure so the history says why.
		return finish("failed", err.Error()+driver.DeviceSaid(raw), "", 0)
	}
	// Redaction comments carry a placeholder for the device name; fill it in
	// so the stored file names the device to fetch the complete config from.
	clean := driver.NameRedactions(drv.Clean(raw), dev.Name)
	if strings.TrimSpace(clean) == "" {
		why := "captured empty configuration" + driver.DeviceSaid(raw)
		e.logf("  %s\n", why)
		return finish("failed", why, "", 0)
	}
	e.logf("  captured %d bytes, saving to git\n", len(clean))

	relPath := dev.Name + ".cfg"
	if dev.Group != "" {
		relPath = path.Join(dev.Group, relPath)
	}
	msg := fmt.Sprintf("backup %s @ %s", dev.Name, started.Format(time.RFC3339))
	sr, err := e.Git.Save(relPath, clean, msg)
	if err != nil {
		return finish("failed", "git: "+err.Error(), "", len(clean))
	}
	if sr.Changed {
		return finish("success", "configuration updated", sr.Commit, sr.Bytes)
	}
	return finish("unchanged", "no configuration change", sr.Commit, sr.Bytes)
}

// CaptureRaw fetches a device's configuration exactly as the device sent it
// (after the driver's PostProcess formatting, but with no Strip, StripBlocks
// or Mask rules and no dynamic-string masking), for writing and debugging
// strip rules. It may contain secrets the normal backup masks, so nothing is
// committed or recorded as a backup run.
func (e *Engine) CaptureRaw(ctx context.Context, name string) (string, error) {
	dev, err := e.Store.GetDevice(name)
	if err != nil {
		return "", err
	}
	drv, _ := driver.Get(dev.Driver)
	raw, err := e.capture(ctx, dev, drv)
	if err != nil {
		return "", err
	}
	return drv.CleanRaw(raw), nil
}

// capture connects to dev and returns the combined, post-processed output of
// drv's Config commands. Errors are worded for a backup run's message and
// return whatever the device said before the failure, so the run can record
// the reason.
func (e *Engine) capture(ctx context.Context, dev *store.Device, drv driver.Driver) (string, error) {
	if dev.Credential == nil {
		return "", fmt.Errorf("device has no credential")
	}
	if drv.Prepare != nil {
		drv = drv.Prepare(drv)
	}

	// Transport precedence: a device can pin its own ("routeros-api"), else the
	// driver's preferred transport (MikroTik pins "ssh-exec"), else the engine
	// default (interactive ssh).
	transportName := e.Transport
	if drv.Transport != "" {
		transportName = drv.Transport
	}
	if dev.Transport != "" {
		transportName = dev.Transport
	}
	tr, err := transport.Get(transportName)
	if err != nil {
		return "", err
	}
	e.logf("  using transport %q, driver %q\n", transportName, drv.Name)

	// A run's own overrides (backup run --cmd-timeout/--idle-timeout) win, so
	// a device that needs more room can be retried once without editing it.
	cmd, idle := time.Duration(dev.CmdTimeout)*time.Second, time.Duration(dev.IdleTimeout)*time.Millisecond
	if e.CmdTimeout > 0 {
		cmd = e.CmdTimeout
	}
	if e.IdleTimeout > 0 {
		idle = e.IdleTimeout
	}
	tgt := transport.Target{
		Name:        dev.Name,
		Host:        dev.Host,
		Port:        dev.Port,
		Username:    dev.Credential.Username,
		Password:    dev.Credential.Password,
		PrivateKey:  []byte(dev.Credential.PrivateKey),
		Enable:      dev.Credential.Enable,
		Timeout:     e.Timeout,
		RawOutput:   drv.BinarySafe,
		CmdTimeout:  cmd,
		IdleTimeout: idle,
		Debug:       e.Debug,
	}

	if e.Debug != nil {
		fmt.Fprintf(e.Debug, "=== %s (%s:%d, transport %s, driver %s) ===\n", dev.Name, dev.Host, dev.Port, transportName, drv.Name)
	}
	dialCtx, cancel := context.WithTimeout(ctx, e.Timeout)
	defer cancel()
	sess, err := tr.Dial(dialCtx, tgt)
	if err != nil {
		e.logf("  connect FAILED: %v\n", err)
		return "", fmt.Errorf("connect: %w", err)
	}
	defer sess.Close()
	elevate := drv.Enable != "" && dev.Credential.Enable != ""
	e.logf("  connected, running %d init command(s) (elevate: %v)\n", len(drv.Init)+btoi(elevate), elevate)

	// Elevate to privileged mode first, but only when the credential can
	// answer the prompt: a Cisco account that lands in user EXEC cannot dump
	// its running config, and the interactive transport rejects an enable
	// prompt it has no password for.
	init := drv.Init
	if elevate {
		init = append([]string{drv.Enable}, init...)
	}
	for _, c := range init {
		out, err := sess.SendCommand(c)
		if err != nil {
			e.logf("  init %q FAILED: %v\n", c, err)
			// Hand back what the device said, so the run records why.
			return out, fmt.Errorf("init command %q: %w", c, err)
		}
	}
	e.logf("  collecting config (%d command(s))\n", len(drv.Config))

	var buf strings.Builder
	for _, c := range drv.Config {
		out, err := sess.SendCommand(c)
		if err != nil {
			e.logf("  config %q FAILED: %v\n", c, err)
			// As above: the partial capture is what explains the failure
			// (device.DeviceSaid reads the last console line out of it).
			return buf.String() + out, fmt.Errorf("config command %q: %w", c, err)
		}
		buf.WriteString(out)
		// Framing newline between commands, except for BinarySafe drivers
		// whose bytes must reach PostProcess untouched.
		if !drv.BinarySafe && !strings.HasSuffix(out, "\n") {
			buf.WriteByte('\n')
		}
	}

	if drv.PostProcess == nil {
		return buf.String(), nil
	}
	return drv.PostProcess(buf.String())
}

// btoi is 1 for true, 0 for false.
func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
