package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// main готовит подписанный архив или проверяет ответ сервиса через Unix socket.
func main() {
	var err error
	switch os.Args[1] {
	case "prepare":
		err = prepare(os.Args[2])
	case "probe":
		err = probe()
	default:
		err = fmt.Errorf("unknown smoke mode")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// binding создаёт стабильную привязку синтетического ответа к тестовому запуску.
func binding(kind string) map[string]any {
	return map[string]any{"Kind": kind, "Environment": "testnet", "Account": "synthetic", "UID": "42", "Strategy": "momentum", "Run": "week", "Plan": strings.Repeat("a", 64), "Config": strings.Repeat("b", 64), "Revision": 1}
}

// prepare записывает подписанный архив и печатает временные тестовые ключи.
func prepare(folder string) error {
	archivePub, archivePrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	socketPub, socketPrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	from, until := now.Add(-time.Minute), now.Add(-time.Second)
	startup, equity := binding("startup"), binding("equity")
	equity["From"], equity["Until"] = from, until
	raw, err := json.Marshal(map[string]any{"Replies": []any{
		map[string]any{"Query": startup, "IssuedAt": now, "AsOf": from, "CoveredFrom": from, "CoveredUntil": until, "BaselineRef": "fixture", "CoverageRef": "coverage", "Positions": map[string]string{"BTCUSDT": "0"}, "Cash": []any{}},
		map[string]any{"Query": equity, "IssuedAt": now, "AsOf": until, "CoveredFrom": from, "CoveredUntil": until, "CoverageRef": "coverage", "Fills": []any{}, "Cash": []any{}, "Marks": map[string]any{"BTCUSDT": map[string]any{"Price": "1", "EffectiveFrom": from, "VerifiedThrough": until}}},
	}})
	if err != nil {
		return err
	}
	envelope, err := json.Marshal(map[string]any{"Payload": json.RawMessage(raw), "Signature": base64.StdEncoding.EncodeToString(ed25519.Sign(archivePrivate, raw))})
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(folder, "evidence.json"), envelope, 0o644); err != nil {
		return err
	}
	keys := map[string]string{"MOMENTUM_TESTNET_EVIDENCE_ARCHIVE_PUBLIC_KEY": base64.StdEncoding.EncodeToString(archivePub), "MOMENTUM_TESTNET_EVIDENCE_SIGNER_SEED": base64.StdEncoding.EncodeToString(socketPrivate.Seed()), "MOMENTUM_TESTNET_EVIDENCE_PUBLIC_KEY": base64.StdEncoding.EncodeToString(socketPub)}
	return json.NewEncoder(os.Stdout).Encode(keys)
}

// probe проверяет подпись, nonce и содержимое ответа из второго контейнера.
func probe() error {
	if os.Getuid() != 65532 || os.Getgid() != 65532 {
		return fmt.Errorf("unexpected Compose runtime identity: uid=%d gid=%d", os.Getuid(), os.Getgid())
	}
	client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", "/run/momentum-evidence/evidence.sock")
	}}}
	query := binding("startup")
	query["Nonce"] = "compose-probe"
	data, _ := json.Marshal(query)
	response, err := client.Post("http://momentum-evidence/v1/evidence", "application/json", bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil {
		return err
	}
	pin, _ := base64.StdEncoding.DecodeString(os.Getenv("MOMENTUM_TESTNET_EVIDENCE_PUBLIC_KEY"))
	signature, _ := base64.StdEncoding.DecodeString(response.Header.Get("X-Momentum-Evidence-Signature"))
	var reply struct {
		Query     map[string]any
		Positions map[string]string
	}
	if len(pin) != ed25519.PublicKeySize || response.StatusCode != http.StatusOK || !ed25519.Verify(pin, body, signature) || json.Unmarshal(body, &reply) != nil || reply.Query["Nonce"] != "compose-probe" || reply.Positions["BTCUSDT"] != "0" {
		return fmt.Errorf("invalid signed response from Compose socket")
	}
	fmt.Println("signed archive verified across Compose containers")
	return nil
}
