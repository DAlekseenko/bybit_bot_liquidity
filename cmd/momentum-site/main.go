// Команда momentum-site открывает проверенный отчёт одного бэктеста на loopback.
package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"bybit_bot_liquidity/internal/controlapi/auth"
	"bybit_bot_liquidity/internal/controlapi/performance"
)

type siteConfig struct {
	addr, strategy, run, directory string
	maxAge                         time.Duration
}

type principalKey struct{}

// main запускает только закрытый сервер отчёта и обрабатывает остановку оператора.
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := serve(ctx, os.Args[1:], os.Getenv("MOMENTUM_SITE_PASSWORD"), os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// parseSite проверяет параметры отчёта и запрещает любой внешний интерфейс.
func parseSite(args []string) (siteConfig, error) {
	var cfg siteConfig
	f := flag.NewFlagSet("momentum-site", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&cfg.addr, "listen", "", "")
	f.StringVar(&cfg.strategy, "strategy", "", "")
	f.StringVar(&cfg.run, "run", "", "")
	f.StringVar(&cfg.directory, "report-dir", "", "")
	f.DurationVar(&cfg.maxAge, "max-source-age", 0, "")
	if f.Parse(args) != nil || f.NArg() != 0 {
		return siteConfig{}, errors.New("invalid site arguments")
	}
	address, err := netip.ParseAddrPort(cfg.addr)
	if err != nil || !address.Addr().IsLoopback() || address.Addr().Zone() != "" {
		return siteConfig{}, errors.New("listen requires a literal loopback address and port")
	}
	return cfg, nil
}

// serve обслуживает локальный listener до отмены контекста и дожидается завершения активных запросов.
func serve(ctx context.Context, args []string, password string, out io.Writer) error {
	cfg, err := parseSite(args)
	if err != nil {
		return err
	}
	h, err := privateReport(cfg, password)
	if err != nil {
		return err
	}
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", cfg.addr)
	if err != nil {
		return errors.New("cannot open local report listener")
	}
	defer listener.Close()
	server := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	if _, err := fmt.Fprintln(out, "http://"+listener.Addr().String()); err != nil {
		return errors.New("cannot report listener address")
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(stop); err != nil {
			_ = server.Close()
			return err
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// privateReport связывает единственный серверный grant с проверенным локальным паролем.
func privateReport(cfg siteConfig, password string) (http.Handler, error) {
	if password == "" {
		return nil, errors.New("set MOMENTUM_SITE_PASSWORD")
	}
	digest := sha256.Sum256([]byte(password))
	bound, err := auth.NewServicePrincipal("momentum-site", "local-reader", []auth.Grant{{Role: auth.RoleRead, ScopeType: auth.ScopeRun, Scope: auth.Scope{StrategyID: cfg.strategy, Environment: auth.EnvironmentBacktest, RunID: &cfg.run}}})
	if err != nil {
		return nil, errors.New("invalid report scope")
	}
	api, err := performance.NewHandler(performance.Config{StrategyID: cfg.strategy, Directories: map[string]string{cfg.run: cfg.directory}, MaxSourceAge: cfg.maxAge, Now: time.Now,
		Principal: func(ctx context.Context) (auth.Principal, bool) {
			p, ok := ctx.Value(principalKey{}).(auth.Principal)
			return p, ok
		}})
	if err != nil {
		return nil, err
	}
	screen, err := reportScreen(cfg, api)
	if err != nil {
		return nil, err
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		user, pw, ok := r.BasicAuth()
		got := sha256.Sum256([]byte(pw))
		if !ok || user != "operator" || subtle.ConstantTimeCompare(got[:], digest[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Momentum", charset="UTF-8"`)
			http.Error(w, "Требуется вход", http.StatusUnauthorized)
			return
		}
		screen.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, bound)))
	}), nil
}
