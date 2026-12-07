package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type diskEvidenceArchive struct {
	path string
	key  ed25519.PublicKey
}

type signedEvidenceFile struct {
	Payload   json.RawMessage
	Signature string
}

// Lookup перечитывает единый подписанный архив при каждом запросе; неполное обновление закрывает доступ.
func (a diskEvidenceArchive) Lookup(ctx context.Context, q evidenceQuery) (evidenceReply, error) {
	for {
		if err := ctx.Err(); err != nil {
			return evidenceReply{}, err
		}
		archive, err := a.read()
		if err != nil {
			return evidenceReply{}, err
		}
		reply, err := archive.Lookup(ctx, q)
		if err != nil {
			return evidenceReply{}, err
		}
		if q.Kind != "startup" || reply.CoveredUntil.After(q.Until) {
			return reply, nil
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return evidenceReply{}, ctx.Err()
		case <-timer.C:
		}
	}
}

// read ограничивает размер обычного файла и сверяет подпись его неизменяемого содержимого.
func (a diskEvidenceArchive) read() (*evidenceArchive, error) {
	f, err := os.OpenFile(a.path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errEvidenceArchive
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > evidenceLimit+4096 {
		return nil, errEvidenceArchive
	}
	raw, err := io.ReadAll(io.LimitReader(f, evidenceLimit+4097))
	if err != nil || len(raw) > evidenceLimit+4096 {
		return nil, errEvidenceArchive
	}
	var envelope signedEvidenceFile
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&envelope) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, errEvidenceArchive
	}
	return newVerifiedEvidenceArchive(envelope.Payload, envelope.Signature, a.key)
}

// serveTestnetEvidence запускает только локальный read-only регистратор подписанного архива.
func serveTestnetEvidence(ctx context.Context, args []string, now func() time.Time) error {
	flags := flag.NewFlagSet("testnet evidence-serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	socket := flags.String("socket", "", "")
	path := flags.String("archive", "", "")
	maxAge := flags.Duration("max-age", 0, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || !filepath.IsAbs(*socket) || !filepath.IsAbs(*path) || *maxAge <= 0 || *maxAge > 24*time.Hour || now == nil {
		return errors.New("absolute Testnet evidence paths and explicit max-age required")
	}
	archiveKey, aErr := base64.StdEncoding.Strict().DecodeString(os.Getenv("MOMENTUM_TESTNET_EVIDENCE_ARCHIVE_PUBLIC_KEY"))
	signingSeed, sErr := base64.StdEncoding.Strict().DecodeString(os.Getenv("MOMENTUM_TESTNET_EVIDENCE_SIGNER_SEED"))
	if aErr != nil || sErr != nil || len(archiveKey) != ed25519.PublicKeySize || len(signingSeed) != ed25519.SeedSize {
		return errors.New("evidence registry keys unavailable for Testnet")
	}
	signer := ed25519.NewKeyFromSeed(signingSeed)
	if bytes.Equal(archiveKey, signer.Public().(ed25519.PublicKey)) {
		return errors.New("archive and socket signing keys must differ for Testnet")
	}
	store := diskEvidenceArchive{path: *path, key: archiveKey}
	if _, err := store.read(); err != nil {
		return err
	}
	listener, lock, err := listenEvidenceSocket(*socket)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer listener.Close()
	if err := os.Chmod(*socket, 0o660); err != nil {
		return errors.New("cannot restrict Testnet evidence socket permissions")
	}
	srv := &http.Server{Handler: evidenceRegistryHandler{archive: store, key: signer, now: now, maxAge: *maxAge}, ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout: 4 * time.Second, WriteTimeout: 10 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	if err := srv.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		return errors.New("evidence Unix socket stopped for Testnet")
	}
	return nil
}

// listenEvidenceSocket удерживает единственного регистратора и восстанавливает отмеченный сокет после аварии.
func listenEvidenceSocket(path string) (net.Listener, *os.File, error) {
	const marker = "momentum-testnet-evidence-v1"
	denied := errors.New("cannot acquire Testnet evidence Unix socket")
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, nil, denied
	}
	owned := false
	defer func() {
		if !owned {
			_ = lock.Close()
		}
	}()
	info, err := lock.Stat()
	if err != nil || !info.Mode().IsRegular() || syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil, nil, denied
	}
	stale, err := os.Lstat(path)
	if err == nil {
		owner, readErr := io.ReadAll(io.LimitReader(lock, int64(len(marker)+1)))
		if readErr != nil || string(owner) != marker || stale.Mode()&os.ModeSocket == 0 {
			return nil, nil, denied
		}
		active, dialErr := net.DialTimeout("unix", path, 100*time.Millisecond)
		if dialErr == nil {
			active.Close()
			return nil, nil, denied
		}
		current, statErr := os.Lstat(path)
		if !errors.Is(dialErr, syscall.ECONNREFUSED) || statErr != nil || !os.SameFile(stale, current) || os.Remove(path) != nil {
			return nil, nil, denied
		}
	} else if !os.IsNotExist(err) {
		return nil, nil, denied
	}
	// Маркер должен пережить сбой между созданием сокета и первым ответом.
	if lock.Truncate(0) != nil {
		return nil, nil, denied
	}
	if _, err := lock.WriteAt([]byte(marker), 0); err != nil || lock.Sync() != nil {
		return nil, nil, denied
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, nil, denied
	}
	owned = true
	return listener, lock, nil
}
