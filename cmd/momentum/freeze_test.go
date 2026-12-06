package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/history"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// TestFreezeDatasetCLI проверяет публикацию двух параллельных CLI, позднюю запись и конфликты на диске.
func TestFreezeDatasetCLI(t *testing.T) {
	db := testJournal(t)
	ctx := t.Context()
	if err := storage.MigrateMomentumPostgres(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := storage.RegisterDataset(ctx, db, "testnet", "cli-freeze"); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	source := filepath.Join(root, "assumptions.txt")
	if err := os.WriteFile(source, []byte("configured offline benchmark"), 0600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(root, "frozen")
	args := []string{"freeze-dataset", "-environment", "testnet", "-dataset", "cli-freeze", "-symbols", "ETHUSDT,HYPEUSDT,BTCUSDT", "-start", "2026-10-01T00:00:00Z", "-end", "2026-10-03T00:00:00Z", "-loaded-at", "2026-10-04T00:00:00Z", "-assumptions", source, "-assumptions-format", "model/fixture-v1", "-output", output + string(os.PathSeparator), "-timeout", "30s"}
	type result struct {
		stdout string
		err    error
	}
	results := make([]result, 2)
	var group sync.WaitGroup
	for i := range results {
		group.Add(1)
		go func() {
			defer group.Done()
			var out bytes.Buffer
			err := run(args, &out, rejectedTransport{t})
			results[i] = result{strings.TrimSpace(out.String()), err}
		}()
	}
	group.Wait()
	for _, r := range results {
		if r.err != nil || len(r.stdout) != 64 || r.stdout != results[0].stdout {
			t.Fatalf("concurrent: %+v", results)
		}
	}
	selector := data.ManifestSelector{Environment: "testnet", DatasetID: "cli-freeze", SHA256: results[0].stdout}
	frozen, err := backtest.LoadFrozenDataset(ctx, os.DirFS(output), selector)
	if err != nil || len(frozen.Manifest.Streams) != 15 {
		t.Fatal("load frozen", err)
	}
	args[18] = output
	var out bytes.Buffer
	if err := run(args, &out, rejectedTransport{t}); err != nil || strings.TrimSpace(out.String()) != selector.SHA256 {
		t.Fatalf("idempotence: %q %v", out.String(), err)
	}
	objects := filepath.Join(output, "objects")
	if err := os.Chmod(objects, 0755); err != nil {
		t.Fatal(err)
	}
	if err := run(args, io.Discard, rejectedTransport{t}); !errors.Is(err, history.ErrFreezePublication) {
		t.Fatal("неприватный каталог", err)
	}
	if err := os.Chmod(objects, 0700); err != nil {
		t.Fatal(err)
	}
	foreign := filepath.Join(output, "foreign")
	if err := os.WriteFile(foreign, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(args, io.Discard, rejectedTransport{t}); !errors.Is(err, history.ErrFreezePublication) {
		t.Fatal("foreign file", err)
	}
	if raw, err := os.ReadFile(foreign); err != nil || string(raw) != "keep" {
		t.Fatal("foreign file changed", err)
	}
	if err := os.Remove(foreign); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO momentum.funding VALUES('testnet','cli-freeze','BTCUSDT','2026-10-01T00:00:00Z',0)`); err != nil {
		t.Fatal(err)
	}
	if err := run(args, io.Discard, rejectedTransport{t}); !errors.Is(err, history.ErrFreezePublication) {
		t.Fatal("late data overwrote output", err)
	}
	if _, err := backtest.LoadFrozenDataset(ctx, os.DirFS(output), selector); err != nil {
		t.Fatal("original after conflict", err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(output, link); err != nil {
		t.Fatal(err)
	}
	args[18] = link
	if err := run(args, io.Discard, rejectedTransport{t}); !errors.Is(err, history.ErrFreezePublication) {
		t.Fatal("symlink", err)
	}
}

// TestFreezeDatasetInvalid отклоняет некорректный ввод до открытия базы.
func TestFreezeDatasetInvalid(t *testing.T) {
	args := []string{"freeze-dataset", "-environment", "testnet", "-dataset", "cli", "-symbols", "ETHUSDT,HYPEUSDT,BTCUSDT", "-start", "2026-10-01T00:00:00Z", "-end", "2026-10-03T00:00:00Z", "-loaded-at", "2026-10-04T00:00:00Z", "-assumptions", "local", "-assumptions-format", "model/fixture-v1", "-output", "dir", "-timeout", "1s"}
	for i, v := range map[int]string{2: "other", 4: "", 6: "BTCUSDT,BTCUSDT,HYPEUSDT", 8: "2026-10-01T00:00:01Z", 10: "2025-10-01T00:00:00Z", 12: "missing", 14: "", 16: "", 18: "", 20: "0s"} {
		bad := append([]string(nil), args...)
		bad[i] = v
		if err := run(bad, io.Discard, rejectedTransport{t}); !errors.Is(err, history.ErrHistoryCaptureArgument) {
			t.Fatalf("%d: %v", i, err)
		}
	}
}
