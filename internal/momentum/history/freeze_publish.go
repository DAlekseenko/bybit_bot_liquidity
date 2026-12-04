package history

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"bybit_bot_liquidity/internal/momentum/data"
)

// ErrFreezePublication означает невозможность подтвердить точную локальную копию датасета.
var ErrFreezePublication = errors.New("cannot publish immutable frozen history")

// WriteFrozenHistory атомарно делает доступным заранее проверенный непустой каталог.
func WriteFrozenHistory(ctx context.Context, output string, bundle FrozenHistory) error {
	if ctx == nil || output == "" || len(bundle.Objects) == 0 {
		return ErrFreezePublication
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	output = filepath.Clean(output)
	sum := sha256.Sum256(bundle.Manifest)
	if hex.EncodeToString(sum[:]) != bundle.SHA256 {
		return ErrFreezePublication
	}
	var id struct {
		Source data.ManifestSource `json:"source"`
	}
	if err := json.Unmarshal(bundle.Manifest, &id); err != nil {
		return ErrFreezePublication
	}
	m, err := data.DecodeManifest(bundle.Manifest, data.ManifestSelector{Environment: id.Source.Environment, DatasetID: id.Source.DatasetID, SHA256: bundle.SHA256})
	if err != nil || data.CheckManifestContentBindings(m, bundle.Objects) != nil {
		return ErrFreezePublication
	}
	refs := map[string]bool{m.MarginEvidence.SHA256: true, m.ModelAssumptions.SHA256: true}
	for _, s := range m.Streams {
		refs[s.Content.SHA256] = true
		refs[s.Coverage.SHA256] = true
	}
	if len(bundle.Objects) != len(refs) {
		return ErrFreezePublication
	}
	for hash, v := range bundle.Objects {
		sum := sha256.Sum256(v)
		if !refs[hash] || len(v) == 0 || hex.EncodeToString(sum[:]) != hash {
			return ErrFreezePublication
		}
	}
	if _, err := os.Lstat(output); err == nil {
		return compareFrozenHistory(ctx, output, bundle)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrFreezePublication
	}
	stage, err := os.MkdirTemp(filepath.Dir(output), ".momentum-freeze-*")
	if err != nil {
		return ErrFreezePublication
	}
	defer os.RemoveAll(stage)
	objects := filepath.Join(stage, "objects")
	if err := os.Mkdir(objects, 0700); err != nil {
		return ErrFreezePublication
	}
	for hash, raw := range bundle.Objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(objects, hash+".bin"), raw, 0600); err != nil {
			return ErrFreezePublication
		}
	}
	if err := os.WriteFile(filepath.Join(stage, "manifest.json"), bundle.Manifest, 0600); err != nil {
		return ErrFreezePublication
	}
	if err := compareFrozenHistory(ctx, stage, bundle); err != nil {
		return err
	}
	// Каждый конкурент публикует целиком заполненную папку. Существующий результат
	// проверяется побайтно, в том числе если другой процесс первым завершил rename.
	if _, err := os.Lstat(output); err == nil {
		return compareFrozenHistory(ctx, output, bundle)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ErrFreezePublication
	}
	if err := os.Rename(stage, output); err != nil {
		return compareFrozenHistory(ctx, output, bundle)
	}
	return nil
}

// compareFrozenHistory проверяет ровно два элемента в корне и все объекты без перехода по симлинкам.
func compareFrozenHistory(ctx context.Context, dir string, bundle FrozenHistory) error {
	root, err := os.Lstat(dir)
	if err != nil || !root.IsDir() || root.Mode().Perm()&0077 != 0 {
		return ErrFreezePublication
	}
	top, err := os.ReadDir(dir)
	if err != nil || len(top) != 2 || top[0].Name() != "manifest.json" || top[1].Name() != "objects" || !top[1].IsDir() {
		return ErrFreezePublication
	}
	if err := matchFrozenFile(filepath.Join(dir, "manifest.json"), bundle.Manifest); err != nil {
		return err
	}
	objects := filepath.Join(dir, "objects")
	info, err := os.Lstat(objects)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return ErrFreezePublication
	}
	all, err := os.ReadDir(objects)
	if err != nil || len(all) != len(bundle.Objects) {
		return ErrFreezePublication
	}
	for hash, raw := range bundle.Objects {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := matchFrozenFile(filepath.Join(dir, "objects", hash+".bin"), raw); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// matchFrozenFile сравнивает с ожидаемыми байтами только обычный приватный файл точного размера.
func matchFrozenFile(path string, want []byte) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() != int64(len(want)) {
		return ErrFreezePublication
	}
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, want) {
		return ErrFreezePublication
	}
	return nil
}
