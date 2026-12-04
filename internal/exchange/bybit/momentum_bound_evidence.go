package bybit

import (
	"context"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrAccountIdentityUnavailable означает, что ключ не подтвердил пользователя Testnet.
var ErrAccountIdentityUnavailable = errors.New("testnet account identity unavailable")

// ErrAccountIdentityMismatch означает расхождение UID ключа и привязки счёта.
var ErrAccountIdentityMismatch = errors.New("testnet account identity mismatch")

// StartupAccountMapping содержит серверную привязку локального имени счёта к UID Bybit.
type StartupAccountMapping struct {
	AccountID string
	UID       string
}

// BoundStartupEvidence связывает проверенный UID и время наблюдения с данными одного клиента.
type BoundStartupEvidence struct {
	Environment string
	Account     StartupAccountMapping
	VerifiedAt  time.Time
	Evidence    StartupEvidence
}

// ReadBoundMomentumStartupEvidence сверяет владельца Testnet-ключа до чтения инвентаря и истории.
func (c *Client) ReadBoundMomentumStartupEvidence(ctx context.Context, account StartupAccountMapping, req StartupEvidenceRequest) (BoundStartupEvidence, error) {
	uid, err := strconv.ParseUint(account.UID, 10, 64)
	if c == nil || ctx == nil || !req.valid() || account.AccountID == "" || strings.TrimSpace(account.AccountID) != account.AccountID ||
		err != nil || uid == 0 || strconv.FormatUint(uid, 10) != account.UID {
		return BoundStartupEvidence{}, ErrInvalidArgument
	}
	var owner struct {
		UID uint64 `json:"userID"`
	}
	at, err := c.momentumSignedGet(ctx, "/v5/user/query-api", url.Values{}, &owner)
	if err != nil {
		// Ошибка транспорта, API или HTTP может содержать IP и реквизиты ключа.
		return BoundStartupEvidence{}, errors.Join(ErrAccountIdentityUnavailable, ctx.Err())
	}
	if owner.UID == 0 || at.Before(req.End.Add(-time.Millisecond)) {
		return BoundStartupEvidence{}, ErrAccountIdentityUnavailable
	}
	if owner.UID != uid {
		return BoundStartupEvidence{}, ErrAccountIdentityMismatch
	}
	evidence, err := c.ReadMomentumStartupEvidence(ctx, req)
	if err != nil {
		return BoundStartupEvidence{}, errors.Join(ErrStartupEvidenceUnavailable, ctx.Err())
	}
	return BoundStartupEvidence{Environment: "testnet", Account: account, VerifiedAt: at, Evidence: evidence}, nil
}
