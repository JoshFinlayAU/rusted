package backup

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/athenanetworks/rusted/internal/driver"
	"github.com/athenanetworks/rusted/internal/gitstore"
	"github.com/athenanetworks/rusted/internal/store"
	"github.com/athenanetworks/rusted/internal/transport"
)

// fakeTransport returns canned command output so the engine can be exercised
// without a real device. The configuration it returns changes only in a
// volatile timestamp line between calls, which must NOT produce a second commit.
type fakeTransport struct{ calls *int }

func (fakeTransport) Name() string { return "fake" }

func (f fakeTransport) Dial(_ context.Context, _ transport.Target) (transport.Session, error) {
	*f.calls++
	return &fakeSession{call: *f.calls}, nil
}

type fakeSession struct{ call int }

func (s *fakeSession) SendCommand(cmd string) (string, error) {
	if cmd == "show running-config" {
		// Same config, different "last change" timestamp each call.
		ts := "10:00:00 UTC Mon Jun 16 2026"
		if s.call > 1 {
			ts = "23:45:01 UTC Tue Jun 17 2026"
		}
		return "! Last configuration change at " + ts + "\nhostname r1\ninterface Gi0/1\n ip address 10.0.0.1 255.255.255.0\n", nil
	}
	return "", nil
}

func (s *fakeSession) Close() error { return nil }

func TestEngineEndToEnd(t *testing.T) {
	calls := 0
	ft := fakeTransport{calls: &calls}
	transport.Register(ft)
	t.Cleanup(func() { transport.Unregister(ft.Name()) })

	st, err := store.Open(t.TempDir() + "/r.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	gs, err := gitstore.Open(t.TempDir() + "/backups")
	if err != nil {
		t.Fatal(err)
	}

	cid, err := st.CreateCredential(&store.Credential{Name: "c", Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDevice(&store.Device{Name: "r1", Host: "127.0.0.1", Driver: "cisco_ios", CredentialID: cid, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	eng := New(st, gs)
	eng.Transport = "fake"

	// First backup: should commit.
	r1, err := eng.BackupDevice(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if r1.Status != "success" {
		t.Fatalf("first backup status = %q (%s)", r1.Status, r1.Message)
	}
	if r1.Commit == "" {
		t.Fatal("first backup should have a commit hash")
	}

	// Second backup: only the timestamp changed, so it must be unchanged.
	r2, err := eng.BackupDevice(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if r2.Status != "unchanged" {
		t.Fatalf("second backup status = %q (%s); timestamp-only change should be unchanged", r2.Status, r2.Message)
	}

	// History should record both runs.
	hist, err := st.History("r1", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(hist) != 2 {
		t.Fatalf("expected 2 history rows, got %d", len(hist))
	}

	// Stored config must have the timestamp masked.
	cfg, err := gs.Latest("r1.cfg")
	if err != nil {
		t.Fatal(err)
	}
	// cisco_ios strips the volatile "Last configuration change" line entirely,
	// so it must be absent while the real config survives.
	if strings.Contains(cfg, "Last configuration change") {
		t.Fatalf("volatile line should have been stripped; got:\n%s", cfg)
	}
	if !strings.Contains(cfg, "hostname r1") {
		t.Fatalf("stored config missing real content; got:\n%s", cfg)
	}
}

// A FortiGate backup must leave every redaction as a comment naming the device
// and pointing at --raw: the stored file is a configuration an operator may
// load back onto the unit, so no masked or dropped directive may reach it.
func TestFortinetBackupRedactionComments(t *testing.T) {
	var tgt transport.Target
	eng, _, gs := newTestEngine(t, "fortinet", scriptTransport{
		name: "script-forti-redact",
		tgt:  &tgt,
		out: map[string]string{
			"show full-configuration": "#conf_file_ver=7\n" +
				"config system ha\n" +
				"    set password ENC 06xSECRET\n" +
				"end\n" +
				"config vpn certificate local\n" +
				"    edit \"fw.lab.invalid\"\n" +
				"        set private-key \"-----BEGIN ENCRYPTED PRIVATE KEY-----\n" +
				"MIIkeyA\n" +
				"-----END ENCRYPTED PRIVATE KEY-----\"\n" +
				"    next\n" +
				"end\n",
		},
	})
	r, err := eng.BackupDevice(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "success" {
		t.Fatalf("backup status = %q (%s)", r.Status, r.Message)
	}
	cfg, err := gs.Latest("r1.cfg")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"#rusted: volatile save counter (conf_file_ver) removed; full configuration: run 'rusted backup run --raw r1'",
		"#rusted: set password ENC <ENCRYPTED> (secret value redacted, FortiOS re-encrypts it on every save); full configuration: run 'rusted backup run --raw r1'",
		"#rusted: encrypted private key removed, FortiOS re-encrypts it on every save; full configuration: run 'rusted backup run --raw r1'",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("stored config missing comment %q:\n%s", want, cfg)
		}
	}
	for _, unwanted := range []string{"06xSECRET", "MIIkeyA", "conf_file_ver=7"} {
		if strings.Contains(cfg, unwanted) {
			t.Errorf("stored config still holds %q:\n%s", unwanted, cfg)
		}
	}
	for _, ln := range strings.Split(cfg, "\n") {
		if strings.Contains(ln, "<ENCRYPTED>") && !strings.HasPrefix(ln, "#") {
			t.Errorf("masked directive left as a live line: %q", ln)
		}
	}
}

// scriptTransport answers each command from a map and remembers the Target it
// was dialled with.
type scriptTransport struct {
	name string
	out  map[string]string
	tgt  *transport.Target
}

func (s scriptTransport) Name() string { return s.name }

func (s scriptTransport) Dial(_ context.Context, t transport.Target) (transport.Session, error) {
	*s.tgt = t
	return scriptSession(s.out), nil
}

type scriptSession map[string]string

func (s scriptSession) SendCommand(cmd string) (string, error) { return s[cmd], nil }
func (s scriptSession) Close() error                           { return nil }

func newTestEngine(t *testing.T, drv string, tr scriptTransport) (*Engine, *store.Store, *gitstore.Store) {
	t.Helper()
	transport.Register(tr)
	t.Cleanup(func() { transport.Unregister(tr.Name()) })
	st, err := store.Open(t.TempDir() + "/r.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	gs, err := gitstore.Open(t.TempDir() + "/backups")
	if err != nil {
		t.Fatal(err)
	}
	cid, err := st.CreateCredential(&store.Credential{Name: "c", Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDevice(&store.Device{Name: "r1", Host: "127.0.0.1", Driver: drv, CredentialID: cid, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	eng := New(st, gs)
	eng.Transport = tr.name
	return eng, st, gs
}

// A capture that comes back holding only a "Building configuration..." notice
// is an empty configuration, and the failed run must say so with the device's
// own words: it tells the operator the device was still building, not that it
// refused or timed out.
func TestEmptyCaptureReportsWhatTheDeviceSaid(t *testing.T) {
	var tgt transport.Target
	eng, st, gs := newTestEngine(t, "cisco_ios", scriptTransport{
		tgt:  &tgt,
		name: "script-empty",
		out: map[string]string{
			"enable":              "",
			"terminal length 0":   "",
			"terminal width 0":    "",
			"show running-config": "Building configuration...\n",
		},
	})
	r, err := eng.BackupDevice(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "failed" {
		t.Fatalf("status = %q (%s)", r.Status, r.Message)
	}
	if !strings.Contains(r.Message, "captured empty configuration") ||
		!strings.Contains(r.Message, "Building configuration...") {
		t.Fatalf("message does not name what the device said: %q", r.Message)
	}
	// The reason is stored, so 'backup history' (and LibreNMS) show it.
	if hist, _ := st.History("r1", 1); len(hist) != 1 || hist[0].Message != r.Message {
		t.Errorf("history does not record the reason: %+v", hist)
	}
	if cfg, err := gs.Latest("r1.cfg"); err == nil {
		t.Errorf("a failed backup committed a config:\n%s", cfg)
	}
}

// failTransport fails one command the way a transport does: with an error and
// whatever output the device produced before it.
type failTransport struct {
	scriptTransport
	out string
	err error
}

func (f failTransport) Dial(_ context.Context, _ transport.Target) (transport.Session, error) {
	return failSession{scriptSession: scriptSession(f.scriptTransport.out), out: f.out, err: f.err}, nil
}

type failSession struct {
	scriptSession
	out string
	err error
}

func (s failSession) SendCommand(cmd string) (string, error) {
	if cmd == "show running-config" {
		return s.out, s.err
	}
	return s.scriptSession.SendCommand(cmd)
}

// A command that fails mid-capture reports the device's last line too: "% Invalid
// input" is otherwise impossible to tell apart from a dead link.
func TestFailedCommandReportsWhatTheDeviceSaid(t *testing.T) {
	ft := failTransport{
		scriptTransport: scriptTransport{name: "script-fails", out: map[string]string{"terminal length 0": ""}},
		out:             "% Invalid input detected at '^' marker.\n",
		err:             errors.New("device closed the session mid-output"),
	}
	transport.Register(ft)
	t.Cleanup(func() { transport.Unregister(ft.Name()) })

	st, err := store.Open(t.TempDir() + "/r.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	gs, err := gitstore.Open(t.TempDir() + "/backups")
	if err != nil {
		t.Fatal(err)
	}
	cid, err := st.CreateCredential(&store.Credential{Name: "c", Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDevice(&store.Device{Name: "r1", Host: "127.0.0.1", Driver: "cisco_ios", CredentialID: cid, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	eng := New(st, gs)
	eng.Transport = ft.Name()

	r, err := eng.BackupDevice(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "failed" {
		t.Fatalf("status = %q (%s)", r.Status, r.Message)
	}
	if !strings.Contains(r.Message, "Invalid input detected at '^' marker.") {
		t.Fatalf("message does not name what the device said: %q", r.Message)
	}
}

// A run's --cmd-timeout / --idle-timeout override the device's stored values, so
// a slow device can be retried once from the CLI without editing it.
func TestRunTimeoutsOverrideDevice(t *testing.T) {
	var tgt transport.Target
	eng, st, _ := newTestEngine(t, "cisco_ios", scriptTransport{
		name: "script-timeouts",
		tgt:  &tgt,
		out:  map[string]string{"show running-config": "hostname r1\n"},
	})
	d, err := st.GetDevice("r1")
	if err != nil {
		t.Fatal(err)
	}
	d.CmdTimeout, d.IdleTimeout = 3, 100
	if err := st.UpdateDevice(d, nil); err != nil {
		t.Fatal(err)
	}
	eng.CmdTimeout, eng.IdleTimeout = 2*time.Minute, 3*time.Second
	if _, err := eng.BackupDevice(context.Background(), "r1"); err != nil {
		t.Fatal(err)
	}
	if tgt.CmdTimeout != 2*time.Minute {
		t.Errorf("Target.CmdTimeout = %s, want 2m0s (the run's override)", tgt.CmdTimeout)
	}
	if tgt.IdleTimeout != 3*time.Second {
		t.Errorf("Target.IdleTimeout = %s, want 3s (the run's override)", tgt.IdleTimeout)
	}
}

// CaptureRaw shows the unmasked capture but must never commit it or record a
// backup run: it can hold secrets the normal backup masks.
func TestCaptureRawCommitsNothing(t *testing.T) {
	var tgt transport.Target
	eng, st, gs := newTestEngine(t, "fortinet", scriptTransport{
		name: "script-raw",
		tgt:  &tgt,
		out: map[string]string{
			"show full-configuration": "#conf_file_ver=7\nconfig system ha\n    set password ENC 06xSECRET\nend\n",
		},
	})
	out, err := eng.CaptureRaw(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"#conf_file_ver=7", "ENC 06xSECRET"} {
		if !strings.Contains(out, s) {
			t.Errorf("raw capture missing %q:\n%s", s, out)
		}
	}
	if hist, _ := st.History("r1", 0); len(hist) != 0 {
		t.Errorf("CaptureRaw recorded %d run(s)", len(hist))
	}
	if cfg, err := gs.Latest("r1.cfg"); err == nil {
		t.Errorf("CaptureRaw committed a config:\n%s", cfg)
	}
}

// A BinarySafe driver gets RawOutput on its Target, no framing newline between
// commands, and its Prepare/PostProcess run before Clean.
func TestBinarySafeCapture(t *testing.T) {
	var seen string
	driver.Register(driver.Driver{
		Name:         "test_binary",
		BinarySafe:   true,
		RawNormalize: true,
		Prepare: func(d driver.Driver) driver.Driver {
			d.Config = []string{"one", "two"}
			d.PostProcess = func(raw string) (string, error) {
				seen = raw
				return "processed\n", nil
			}
			return d
		},
	})
	var tgt transport.Target
	eng, _, gs := newTestEngine(t, "test_binary", scriptTransport{
		name: "script-binary",
		tgt:  &tgt,
		out:  map[string]string{"one": "a\x00", "two": "b"},
	})
	r, err := eng.BackupDevice(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if r.Status != "success" {
		t.Fatalf("status = %q (%s)", r.Status, r.Message)
	}
	if !tgt.RawOutput {
		t.Error("Target.RawOutput not set for a BinarySafe driver")
	}
	if seen != "a\x00b" {
		t.Errorf("PostProcess got %q, want the bytes untouched", seen)
	}
	if cfg, _ := gs.Latest("r1.cfg"); cfg != "processed\n" {
		t.Errorf("stored %q", cfg)
	}
}

// recTransport records the order commands are sent in.
type recTransport struct {
	name string
	out  map[string]string
	seen *[]string
}

func (t *recTransport) Name() string { return t.name }

func (t *recTransport) Dial(_ context.Context, _ transport.Target) (transport.Session, error) {
	return recSession{scriptSession(t.out), t.seen}, nil
}

// recSession records the order commands are sent in.
type recSession struct {
	scriptSession
	seen *[]string
}

func (r recSession) SendCommand(cmd string) (string, error) {
	*r.seen = append(*r.seen, cmd)
	return r.scriptSession.SendCommand(cmd)
}

// A driver with an Enable command must run it before Init when (and only when)
// the credential has an enable password: a Cisco account in user EXEC cannot
// dump its running config without elevating first.
func TestEnableCommand(t *testing.T) {
	for _, tc := range []struct {
		name      string
		enable    string // credential's enable password ("" = none)
		wantFirst string // first command the session must see
	}{{"with secret", "s3cret", "enable"}, {"without secret", "", "terminal length 0"}} {
		t.Run(tc.name, func(t *testing.T) {
			var seen []string
			tr := &recTransport{
				name: "rec-" + tc.name,
				out: map[string]string{
					"enable":              "",
					"terminal length 0":   "",
					"show running-config": "hostname r1\n",
				},
				seen: &seen,
			}
			transport.Register(tr)
			t.Cleanup(func() { transport.Unregister(tr.Name()) })

			st, err := store.Open(t.TempDir() + "/r.db")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			gs, err := gitstore.Open(t.TempDir() + "/backups")
			if err != nil {
				t.Fatal(err)
			}
			cid, err := st.CreateCredential(&store.Credential{Name: "c", Username: "u", Password: "p", Enable: tc.enable})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateDevice(&store.Device{Name: "r1", Host: "127.0.0.1", Driver: "cisco_nxos", CredentialID: cid, Enabled: true}); err != nil {
				t.Fatal(err)
			}

			eng := New(st, gs)
			eng.Transport = tr.name
			r, err := eng.BackupDevice(context.Background(), "r1")
			if err != nil {
				t.Fatal(err)
			}
			if r.Status != "success" {
				t.Fatalf("status = %q (%s)", r.Status, r.Message)
			}
			if len(seen) == 0 || seen[0] != tc.wantFirst {
				t.Fatalf("first command = %v, want first %q", seen, tc.wantFirst)
			}
		})
	}
}
