package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/config"
	orderdispatch "bybit_bot_liquidity/internal/momentum/dispatch"
	"bybit_bot_liquidity/internal/momentum/execution"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// weeklySource предоставляет независимый checkpoint, покрытие истории и учётные факты на cutoff брокера.
type weeklySource interface {
	Audit(context.Context, storage.TestnetPlanApproval, bybit.StartupAccountMapping) (startupAuditRequest, error)
	Equity(context.Context, storage.TestnetPlanApproval, bybit.StartupAccountMapping, time.Time, time.Time) (execution.EquityWindow, auditSource, error)
}

// weeklyRun связывает разрешение оператора с проверенной областью, каналом Testnet и одним владельцем.
type weeklyRun struct {
	approval storage.TestnetPlanApproval
	account  bybit.StartupAccountMapping
	db       *sql.DB
	owner    *storage.ExecutionOwner
	client   *bybit.Client
	source   weeklySource
	now      func() time.Time
}

// runTestnetWeekly исполняет один явно названный недельный план до завершения, отказа или истечения допуска.
func runTestnetWeekly(ctx context.Context, args []string, out io.Writer, rt paperRuntime, source weeklySource) (result error) {
	f := flag.NewFlagSet("testnet run", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var a storage.TestnetPlanApproval
	path := f.String("config", "", "")
	f.StringVar(&a.RunID, "run", "", "")
	f.StringVar(&a.PlanHash, "plan-hash", "", "")
	f.StringVar(&a.ConfigHash, "config-hash", "", "")
	f.Uint64Var(&a.ControlRevision, "control-revision", 0, "")
	f.StringVar(&a.Scope.AccountID, "account", "", "")
	f.StringVar(&a.Scope.StrategyID, "strategy", "", "")
	until := f.String("until", "", "")
	send := f.Bool("approve-send", false, "")
	flags := map[string]bool{}
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			if flags[name] {
				return errors.New("duplicate Testnet run parameter")
			}
			flags[name] = true
		}
	}
	if f.Parse(args) != nil || f.NArg() != 0 || *path == "" || a.RunID == "" || len(a.PlanHash) != 64 || len(a.ConfigHash) != 64 || a.ControlRevision == 0 || !*send {
		return errors.New("explicit Testnet run parameters and approval required")
	}
	var err error
	a.Until, err = time.Parse(time.RFC3339Nano, *until)
	if err != nil || !rt.now().Before(a.Until) {
		return errors.New("testnet approval expired or invalid")
	}
	a.Scope.Environment = "testnet"
	cfg, err := config.Load(*path)
	if err != nil {
		return errors.New("invalid Testnet configuration")
	}
	v := cfg.Values()
	_, hash, err := cfg.Snapshot()
	if err != nil || hash != a.ConfigHash || v.Mode != "testnet" || v.Profile != "baseline_delta_1x" || v.Testnet == nil || a.Scope.AccountID != v.Testnet.AccountID || a.Scope.StrategyID != v.StrategyID {
		return errors.New("approved Testnet scope or configuration mismatch")
	}
	if !v.Testnet.TradingEnabled {
		return errors.New("testnet trading disabled by configuration")
	}
	ctx, cancel := context.WithDeadline(ctx, a.Until)
	defer cancel()
	db, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
	noSource := errors.New("baseline/coverage unverified: dedicated account checkpoint and independent history coverage required")
	if err != nil && source == nil {
		return errors.Join(noSource, safeJournalError(ctx, "cannot open Testnet execution journal", err))
	}
	if err != nil {
		return safeJournalError(ctx, "cannot open Testnet execution journal", err)
	}
	defer db.Close()
	b, err := storage.ReadTestnetRunBinding(ctx, db, a.Scope, a.RunID)
	if err != nil || b.ConfigHash != hash || b.Plan.Plan.Hash() != a.PlanHash || b.Control.Revision != a.ControlRevision {
		return errors.New("matching Testnet run, plan and current control revision required")
	}
	if b.Control.Mode != "ACTIVE" && b.Control.Mode != "HALTED" {
		return errors.New("testnet control does not admit this run")
	}
	scheduled := b.Plan.Plan.Metadata().ScheduledAt.UTC()
	if scheduled.Weekday() != time.Monday || scheduled.Hour() != 0 || scheduled.Minute() != 0 || scheduled.Second() != 0 || scheduled.Nanosecond() != 0 || scheduled.After(rt.now()) {
		return errors.New("scheduled Monday UTC boundary required")
	}
	closed, found, err := storage.ReadRunCompletion(ctx, db, a.RunID)
	if err != nil {
		return err
	}
	if found {
		if b.Control.Mode == "HALTED" {
			return errors.New("testnet execution halted")
		}
		if closed.Outcome != storage.RunCompleted || closed.PlanHash != a.PlanHash || closed.PlanRevision != b.Plan.Plan.Metadata().Revision || closed.Reason != storage.TestnetRunCompletionReason {
			return errors.New("conflicting terminal testnet run")
		}
		return writeWeeklyPhase(out, a.RunID, execution.PhaseDone)
	}
	if source == nil {
		socket, publicKey := os.Getenv("MOMENTUM_TESTNET_EVIDENCE_SOCKET"), os.Getenv("MOMENTUM_TESTNET_EVIDENCE_PUBLIC_KEY")
		if socket == "" && publicKey == "" {
			return noSource
		}
		source, err = newSocketEvidence(socket, publicKey, rt.now, v.Testnet.MaxDataAge, v.Testnet.RESTDeadline)
		if err != nil {
			return err
		}
	}
	uid := bybit.StartupAccountMapping{AccountID: a.Scope.AccountID, UID: os.Getenv("MOMENTUM_TESTNET_ACCOUNT_UID")}
	if uid.UID == "" {
		return errors.New("testnet account UID required")
	}
	client, err := bybit.NewAuthenticatedClient("https://api-testnet.bybit.com", os.Getenv("MOMENTUM_TESTNET_API_KEY"), os.Getenv("MOMENTUM_TESTNET_API_SECRET"), &http.Client{Transport: rt.transport, Timeout: v.Testnet.RESTDeadline})
	if err != nil {
		return errors.New("testnet credentials unavailable")
	}
	host, err := os.Hostname()
	if err != nil {
		return errors.New("local execution owner unavailable")
	}
	id := storage.OwnerIdentity{SessionID: rand.Text(), Environment: "testnet", AccountID: a.Scope.AccountID, StrategyID: a.Scope.StrategyID, Host: host, ProcessID: int64(os.Getpid())}
	o, err := storage.AcquireExecutionOwner(ctx, db, id, rt.now().UTC())
	if err != nil {
		return safeJournalError(ctx, "cannot acquire Testnet execution owner", err)
	}
	defer func() {
		release, stop := context.WithTimeout(context.WithoutCancel(ctx), v.Testnet.RESTDeadline)
		defer stop()
		result = errors.Join(result, o.Release(release, rt.now().UTC()))
	}()
	r := weeklyRun{approval: a, account: uid, db: db, owner: o, client: client, source: source, now: rt.now}
	for {
		if err := o.Heartbeat(ctx, rt.now().UTC()); err != nil {
			return err
		}
		step, err := r.advance(ctx)
		if err != nil {
			return err
		}
		if err = writeWeeklyPhase(out, a.RunID, step.Phase); err != nil || step.Phase == execution.PhaseDone {
			return err
		}
		if step.Phase == execution.PhaseBlocked {
			return fmt.Errorf("testnet phase blocked: %s", step.Reason)
		}
		if err := rt.wait(ctx, v.Testnet.PollInterval); err != nil {
			return err
		}
	}
}

// writeWeeklyPhase сообщает подтверждённую фазу одного запуска.
func writeWeeklyPhase(out io.Writer, run string, phase execution.Phase) error {
	return json.NewEncoder(out).Encode(map[string]string{"phase": string(phase), "run_id": run})
}

// advance повторно сверяет журнал и биржу перед каждым шагом; за шаг отправляется максимум один intent.
func (r weeklyRun) advance(ctx context.Context) (execution.Step, error) {
	a := r.approval
	var latest startupAuditRequest
	refresh := func(ctx context.Context) (startupAuditRequest, error) {
		q, err := r.source.Audit(ctx, a, r.account)
		if err != nil || q.Scope != a.Scope || q.Account != r.account || q.RunID != a.RunID || q.PlanHash != a.PlanHash {
			return startupAuditRequest{}, errors.New("baseline_or_history_coverage_unverified")
		}
		latest = q
		return q, nil
	}
	first, err := refresh(ctx)
	if err != nil {
		return execution.Step{}, err
	}
	rec := recoverTestnetStartup(ctx, r.db, r.owner, r.client, first, refresh)
	if !rec.Reconciled {
		if len(rec.Audit.Findings) > 0 {
			return execution.Step{}, fmt.Errorf("testnet startup blocked: %s", rec.Audit.Findings[0].Kind)
		}
		return execution.Step{}, errors.New("unresolved Testnet startup repairs")
	}
	b := rec.Audit.facts.Binding
	proof := weeklyPreflight{facts: rec.Audit.facts, positions: rec.Audit.verifiedPositions, active: rec.Audit.verifiedOrders, equityAt: func(ctx context.Context, cutoff time.Time) (model.Decimal, error) {
		snapshot := b.Plan.Plan.Snapshot()
		w, source, err := r.source.Equity(ctx, a, r.account, snapshot.CapturedAt(), cutoff)
		if err != nil || source.Environment != a.Scope.Environment || source.Account != r.account || strings.TrimSpace(source.Reference) == "" || !w.From.Equal(snapshot.CapturedAt()) || !w.Until.Equal(cutoff) {
			return model.Decimal{}, errors.New("independent Testnet equity coverage unavailable")
		}
		if !equityCashMatchesStartup(rec.Audit, w) {
			return model.Decimal{}, errors.New("independent Testnet cash evidence changed")
		}
		return execution.ProjectReconciledEquity(snapshot, w)
	}}
	permit, err := storage.NewTestnetPlanPermit(ctx, r.db, r.owner, a)
	if err != nil {
		return execution.Step{}, err
	}
	denials, equity, err := checkTestnetPreflight(ctx, r.client, b, r.now, rec.Audit.observedAt, func() error { return permit.Permit(ctx) }, &proof)
	if err != nil {
		return execution.Step{}, err
	}
	if len(denials) > 0 {
		return execution.Step{}, fmt.Errorf("testnet preflight blocked: %s", denials[0].Reason)
	}
	if equity != "matched" {
		return execution.Step{}, errors.New("testnet equity cutoff not verified")
	}
	step := proof.step
	if len(step.Send) == 0 && step.Phase != execution.PhaseDone {
		return step, nil
	}
	if proof.validUntil.Before(a.Until) {
		a.Until = proof.validUntil
	}
	permit, err = storage.NewTestnetPlanPermit(ctx, r.db, r.owner, a)
	if err != nil {
		return execution.Step{}, err
	}
	if step.Phase == execution.PhaseDone {
		_, err = permit.CompleteRun(ctx, startupRepairProof(rec.Audit, latest), proof.rules)
		return step, err
	}
	slippage, err := weeklySlippage(b.Config.Values().Testnet.SlippageRate)
	if err != nil {
		return execution.Step{}, err
	}
	d := orderdispatch.Dispatcher{Store: orderdispatch.DBStore{DB: r.db, Environment: a.Scope.Environment, AccountID: a.Scope.AccountID}, Owner: permit, Exchange: r.client, Slippage: slippage}
	_, err = d.Send(ctx, step.Send[0])
	return step, err
}
