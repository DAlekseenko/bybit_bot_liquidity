package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// TestTestnetEvidenceService проверяет чтение нового подписанного архива через штатный Unix-сокет.
func TestTestnetEvidenceService(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "momentum-registry-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	archivePublic, archiveKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signerPublic, signerKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOMENTUM_TESTNET_EVIDENCE_ARCHIVE_PUBLIC_KEY", base64.StdEncoding.EncodeToString(archivePublic))
	t.Setenv("MOMENTUM_TESTNET_EVIDENCE_SIGNER_SEED", base64.StdEncoding.EncodeToString(signerKey.Seed()))
	now := time.Now().UTC().Truncate(time.Millisecond)
	start, first, second := now.Add(-time.Minute), now.Add(-2*time.Second), now.Add(-time.Second)
	clock := func() time.Time { return now }
	account := bybit.StartupAccountMapping{AccountID: "reg-test", UID: "42"}
	approval := storage.TestnetPlanApproval{Scope: storage.ControlScope{Environment: "testnet", AccountID: account.AccountID, StrategyID: "momentum"},
		RunID: "reg-week", PlanHash: strings.Repeat("a", 64), ConfigHash: strings.Repeat("b", 64), ControlRevision: 1}
	binding := evidenceQuery{Environment: "testnet", Account: account.AccountID, UID: account.UID, Strategy: approval.Scope.StrategyID,
		Run: approval.RunID, Plan: approval.PlanHash, Config: approval.ConfigHash, Revision: approval.ControlRevision}
	path, socket := filepath.Join(dir, "archive.json"), filepath.Join(dir, "source.sock")
	write := func(end time.Time, tamper bool) {
		t.Helper()
		head, window := binding, binding
		head.Kind = "startup"
		window.Kind, window.From, window.Until = "equity", start, end
		archive := evidenceArchive{Replies: []evidenceReply{
			{Query: head, IssuedAt: now, AsOf: start, CoveredFrom: start, CoveredUntil: end, BaselineRef: "operator-checkpoint",
				CoverageRef: "operator-ledger", Positions: map[string]string{"BTCUSDT": "1"}, Cash: []evidenceCash{}},
			{Query: window, IssuedAt: now, AsOf: end, CoveredFrom: start, CoveredUntil: end, CoverageRef: "operator-ledger",
				Fills: []evidenceFill{}, Cash: []evidenceCash{}, Marks: map[string]evidenceMark{"BTCUSDT": {"10", start, end}}},
		}}
		raw, err := json.Marshal(archive)
		if err != nil {
			t.Fatal(err)
		}
		sig := ed25519.Sign(archiveKey, raw)
		if tamper {
			sig[0] ^= 1
		}
		buf, err := json.Marshal(signedEvidenceFile{Payload: raw, Signature: base64.StdEncoding.EncodeToString(sig)})
		if err != nil {
			t.Fatal(err)
		}
		tmp := path + ".next"
		if err := os.WriteFile(tmp, buf, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, path); err != nil {
			t.Fatal(err)
		}
	}
	write(first, false)
	archiveStore := diskEvidenceArchive{path: path, key: archivePublic}
	if _, err := archiveStore.read(); err != nil {
		t.Fatalf("valid archive rejected before symlink check: %v", err)
	}
	link := filepath.Join(dir, "archive-link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := (diskEvidenceArchive{path: link, key: archivePublic}).read(); !errors.Is(err, errEvidenceArchive) {
		t.Fatalf("symlink to valid archive accepted: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		done <- serveTestnetEvidence(ctx, []string{"-socket", socket, "-archive", path, "-max-age", "10s"}, clock)
	}()
	for deadline := time.Now().Add(time.Second); ; time.Sleep(time.Millisecond) {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatal(err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("Unix socket did not start")
		}
	}
	source, err := newSocketEvidence(socket, base64.StdEncoding.EncodeToString(signerPublic), clock, 10*time.Second, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r, err := source.Audit(ctx, approval, account)
	if err != nil || !r.End.Equal(first) {
		t.Fatalf("initial archive: %v %v", r.End, err)
	}
	write(second, false)
	loaded, err := (diskEvidenceArchive{path: path, key: archivePublic}).read()
	if err != nil || !loaded.Replies[0].CoveredUntil.Equal(second) {
		t.Fatalf("archive after atomic replacement: %v %v", loaded, err)
	}
	r, err = source.Audit(ctx, approval, account)
	if err != nil || !r.End.Equal(second) {
		t.Fatalf("refreshed archive: %v %v", r.End, err)
	}
	if _, _, err := source.Equity(ctx, approval, account, start, first); err != nil {
		t.Fatal("cutoff inside verified interval", err)
	}
	write(second, true)
	if _, _, err := source.Equity(ctx, approval, account, start, first); !errors.Is(err, errEvidence) {
		t.Fatalf("accepted unverified replacement: %v", err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Unix registry did not shut down")
	}
}

// TestDiskEvidenceArchiveRejectsNonregularFile проверяет отказ от каталога вместо архива.
func TestDiskEvidenceArchiveRejectsNonregularFile(t *testing.T) {
	dir := t.TempDir()
	nonregular := filepath.Join(dir, "directory")
	if err := os.Mkdir(nonregular, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := (diskEvidenceArchive{path: nonregular}).read(); !errors.Is(err, errEvidenceArchive) {
		t.Fatalf("nonregular archive accepted: %v", err)
	}
}

// TestTestnetEvidenceSocketRecovery проверяет монопольное владение и восстановление после SIGKILL.
func TestTestnetEvidenceSocketRecovery(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "momentum-socket-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "owned.sock")
	// Сбой до записи маркера не мешает запуску, если привязка ещё не выполнена.
	if err := os.WriteFile(path+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	first, lock, err := listenEvidenceSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	defer lock.Close()
	if _, _, err := listenEvidenceSocket(path); err == nil {
		t.Fatal("second owner acquired active socket")
	}
	// SIGKILL закрывает дескрипторы без штатного unlink UnixListener.
	first.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, recoveredLock, err := listenEvidenceSocket(path)
	if err != nil {
		t.Fatal(err)
	}
	defer recoveredLock.Close()
	defer restarted.Close()
	foreign := filepath.Join(dir, "foreign.sock")
	if err := os.WriteFile(foreign, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := listenEvidenceSocket(foreign); err == nil {
		t.Fatal("unrelated file accepted as stale socket")
	}
	if got, err := os.ReadFile(foreign); err != nil || string(got) != "keep" {
		t.Fatalf("unrelated file modified: %q %v", got, err)
	}
}
