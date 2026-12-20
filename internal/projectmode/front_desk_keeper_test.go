package projectmode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-workspace-godaemon/internal/commands"
)

func TestDeskBriefAndDeliverySettings(t *testing.T) {
	if got := DeskBriefHashNote("abc123"); !strings.Contains(got, "abc123") {
		t.Fatalf("unexpected DeskBriefHashNote: %q", got)
	}
	if got := DeskBriefPointer(""); !strings.Contains(got, DeskBriefHashCheck) {
		t.Fatalf("unexpected DeskBriefPointer empty: %q", got)
	}
	if got := DeskBriefPointer("h1"); !strings.Contains(got, "h1") {
		t.Fatalf("unexpected DeskBriefPointer explicit: %q", got)
	}
	if (DeliverySettings{Enabled: false, Token: "t"}).Runnable() {
		t.Fatalf("disabled settings must not be runnable")
	}
	if (DeliverySettings{Enabled: true, Token: "   "}).Runnable() {
		t.Fatalf("blank token must not be runnable")
	}
	if !(DeliverySettings{Enabled: true, Token: "tok"}).Runnable() {
		t.Fatalf("enabled+token must be runnable")
	}
}

func TestFrontDeskCredentialModes(t *testing.T) {
	// Legacy delivery mode with runnable token.
	cred := NewFrontDeskCredential(DeliverySettings{Enabled: true, Token: "deliv-tok", TokenSubject: "deliv-sub"}, nil, "proj-1")
	if !cred.DeliveryOn() || !cred.Delivering() || cred.PerSessionMode() {
		t.Fatalf("expected legacy delivering mode")
	}
	overlay, err := cred.LaunchOverlay()
	if err != nil {
		t.Fatalf("LaunchOverlay: %v", err)
	}
	if overlay["QITS_TOKEN"] != "deliv-tok" || overlay[DeskProjectEnv] != "proj-1" {
		t.Fatalf("unexpected overlay: %v", overlay)
	}

	// Legacy delivery disabled falls back to own token.
	own := NewSessionCredentialStore(func() string { return "own-t" }, func() string { return "own-s" }, nil)
	cred2 := NewFrontDeskCredential(DeliverySettings{Enabled: false}, own, "")
	overlay2, err := cred2.LaunchOverlay()
	if err != nil || overlay2["QITS_TOKEN"] != "own-t" {
		t.Fatalf("expected own token overlay, got %v, %v", overlay2, err)
	}
	if _, ok := overlay2[DeskProjectEnv]; ok {
		t.Fatalf("expected no QITS_DESK_PROJECT when projectID empty")
	}

	// Awaiting grace window propagates error.
	now := int64(1000)
	awaitStore := NewSessionCredentialStore(nil, nil, func() int64 { return now })
	awaitStore.OpenWindow(10 * time.Second)
	cred3 := NewFrontDeskCredential(DeliverySettings{Enabled: true}, awaitStore, "p")
	if _, err := cred3.LaunchOverlay(); err == nil {
		t.Fatalf("expected awaiting error")
	}
}

func TestFrontDeskSessionRecordAllBranches(t *testing.T) {
	var nilRec *FrontDeskSessionRecord
	if nilRec.Path() != "" || nilRec.Read() != "" {
		t.Fatalf("nil record should return empty")
	}
	nilRec.Write("s1")

	if NoSessionRecord.Path() != "" || NoSessionRecord.Read() != "" {
		t.Fatalf("NoSessionRecord should return empty")
	}

	tmp := t.TempDir()
	if NewFrontDeskSessionRecord("", "proj") != NoSessionRecord {
		t.Fatalf("empty claudeMount must return NoSessionRecord")
	}
	if NewFrontDeskSessionRecord(tmp, "../bad") != NoSessionRecord {
		t.Fatalf("invalid projectID must return NoSessionRecord")
	}
	fdRec := NewFrontDeskSessionRecord(tmp, "proj-1")
	if !strings.HasSuffix(fdRec.Path(), filepath.Join(".qits", "front-desk", "proj-1.session")) {
		t.Fatalf("unexpected front desk record path: %s", fdRec.Path())
	}

	if NewNamedAgentSessionRecord("", "proj", "bob") != NoSessionRecord {
		t.Fatalf("empty mount must return NoSessionRecord")
	}
	if NewNamedAgentSessionRecord(tmp, "proj", "BAD") != NoSessionRecord {
		t.Fatalf("invalid name must return NoSessionRecord")
	}
	naRec := NewNamedAgentSessionRecord(tmp, "proj-1", "ui-builder")
	if !strings.HasSuffix(naRec.Path(), filepath.Join(".qits", "named-agents", "proj-1", "ui-builder.session")) {
		t.Fatalf("unexpected named agent record path: %s", naRec.Path())
	}
	if SessionRecordForKey(tmp, "proj-1", FrontDeskKey) != NoSessionRecord {
		t.Fatalf("front-desk key must return NoSessionRecord from SessionRecordForKey")
	}
	if r := SessionRecordForKey(tmp, "proj-1", "agent:ui-builder"); r == NoSessionRecord {
		t.Fatalf("named agent key must return real record")
	}

	// Absent file reads empty without warning.
	if fdRec.Read() != "" {
		t.Fatalf("absent file must read empty")
	}
	// Write, idempotent re-write, blank write, and read back.
	fdRec.Write("   ")
	fdRec.Write("sess-1")
	fdRec.Write("sess-1") // unchanged -> no-op
	if got := fdRec.Read(); got != "sess-1" {
		t.Fatalf("Read = %q, want sess-1", got)
	}
	// File with whitespace reads empty.
	wsFile := filepath.Join(tmp, "ws.session")
	_ = os.WriteFile(wsFile, []byte("has space\n"), 0o644)
	if NewSessionRecordAt(wsFile).Read() != "" {
		t.Fatalf("whitespace session id must read empty")
	}
	// Read error (directory at path) triggers warnOnce twice safely.
	dirPath := filepath.Join(tmp, "dir.session")
	_ = os.MkdirAll(dirPath, 0o755)
	badRec := NewSessionRecordAt(dirPath)
	if badRec.Read() != "" || badRec.Read() != "" {
		t.Fatalf("directory read must return empty")
	}
	// Write error (parent is a regular file) triggers warnOnce safely.
	fileParent := filepath.Join(tmp, "file-parent")
	_ = os.WriteFile(fileParent, []byte("x"), 0o644)
	badWrite := NewSessionRecordAt(filepath.Join(fileParent, "x.session"))
	badWrite.Write("s1")
	badWrite.Write("s2")
}

func TestProductionFrontDeskDeskLiveSessionExists(t *testing.T) {
	nilDesk := NewProductionFrontDeskDesk(nil, nil, nil, "", nil)
	if nilDesk.LiveSessionExists() {
		t.Fatalf("nil store/registry must report false")
	}
	store := commands.NewCommandStore()
	reg := commands.NewCommandRegistry(t.TempDir(), time.Second)
	desk := NewProductionFrontDeskDesk(nil, store, reg, "", nil)
	if desk.LiveSessionExists() {
		t.Fatalf("empty store must report false")
	}
	cmd := commands.NewRunningCommand("c1", commands.CommandKindTerminal, "main", "abc", "", "Claude", "", true, "CLAUDE", FrontDeskSurface.Key(), "", time.Now().UTC())
	store.Put(cmd)
	// Not in registry yet -> false.
	if desk.LiveSessionExists() {
		t.Fatalf("command not running in registry must report false")
	}
}

func TestFrontDeskKeeperOnDemandHoldOffAndSessionsMode(t *testing.T) {
	desk := newFakeDesk()
	sched := &syncScheduler{}
	var reports []ReportedSession

	// ON_DEMAND with no delivery: Start logs debug and does not schedule.
	fkOnDemand := NewFrontDeskKeeper(LifecycleOnDemand, nil, desk, DefaultSessionTiming, sched, nil, nil, nil)
	fkOnDemand.ReportTo(nil)
	fkOnDemand.PromptResumesTo(nil)
	fkOnDemand.Start()
	fkOnDemand.Start() // idempotent
	if !fkOnDemand.Started() || fkOnDemand.Wanted() {
		t.Fatalf("expected started=true wanted=false for ON_DEMAND")
	}
	if _, ok := fkOnDemand.KeptCommandID(); ok {
		t.Fatalf("expected no kept command id")
	}

	// Delivery enabled without token and not per-session mode -> HoldOff waiting for delivery rights.
	credWait := NewFrontDeskCredential(DeliverySettings{Enabled: true, Token: ""}, nil, "p")
	fkWait := NewFrontDeskKeeper(LifecycleOnDemand, credWait, desk, DefaultSessionTiming, sched, nil, nil, nil)
	fkWait.ReportTo(func(rep ReportedSession) { reports = append(reports, rep) })
	fkWait.Start()
	sched.drainImmediate()
	if len(reports) == 0 || reports[0].State != ReportedStarting {
		t.Fatalf("expected STARTING while waiting for delivery rights, got %+v", reports)
	}

	// ALWAYS_ON without delivery while another live project.work session exists -> HoldOff.
	desk.liveExists = true
	fkLive := NewFrontDeskKeeper(LifecycleAlwaysOn, nil, desk, DefaultSessionTiming, sched, nil, nil, nil)
	var liveReports []ReportedSession
	fkLive.ReportTo(func(rep ReportedSession) { liveReports = append(liveReports, rep) })
	fkLive.Start()
	sched.drainImmediate()
	if len(liveReports) == 0 || liveReports[0].Detail == nil || !strings.Contains(*liveReports[0].Detail, "live") {
		t.Fatalf("expected hold-off due to live session, got %+v", liveReports)
	}

	// Switching to sessionsMode via Desire(nil) makes Wanted() false.
	fkLive.Desire(nil)
	if fkLive.Wanted() {
		t.Fatalf("expected Wanted=false after Desire(nil)")
	}
	sched.drainImmediate()
	entry := Session{Key: FrontDeskKey, State: DesiredRunning}
	fkLive.Desire(&entry)
	if !fkLive.Wanted() {
		t.Fatalf("expected Wanted=true after Desire(RUNNING)")
	}
	fkLive.Stop()
}
