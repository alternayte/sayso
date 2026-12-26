package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/alternayte/sayso/internal/audit"
)

// PersonalTokenPrefix starts every personal token, so the redactor and the
// middleware know one.
const PersonalTokenPrefix = "sayso_pt_"

const (
	// PersonalTokenLifetime is the time from the creation of a personal
	// token to its expiry.
	PersonalTokenLifetime = 90 * 24 * time.Hour
	// cliCodeLifetime is the time that the CLI has to swap the code of an
	// approved sign-in for a token.
	cliCodeLifetime = 5 * time.Minute
)

const personalTokenKey ctxKey = 101

// ByPersonalToken reports whether the request authenticated with a
// personal token rather than a session.
func ByPersonalToken(ctx context.Context) bool {
	ok, _ := ctx.Value(personalTokenKey).(bool)
	return ok
}

func bearerPersonalToken(r *http.Request) string {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(tok, PersonalTokenPrefix) {
		return ""
	}
	return strings.TrimSpace(tok)
}

// personalTokenUser finds the user of an active personal token and records
// its use. It returns nil for an unknown, expired or revoked token, and for
// a user who is no longer a member.
func (s *Service) personalTokenUser(ctx context.Context, tok string) (*User, error) {
	var id, userID uuid.UUID
	var expires time.Time
	var last *time.Time
	err := s.pool.QueryRow(ctx, `SELECT id, user_id, expires_at, last_used_at FROM personal_tokens WHERE token_hash = $1 AND revoked_at IS NULL`, hashToken(tok)).
		Scan(&id, &userID, &expires, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	now := s.Now()
	if !now.Before(expires) {
		return nil, nil
	}
	q := New(s.pool)
	u, err := q.UserByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	// A token gets the same role checks as a session: a person who leaves
	// the organization loses the token at the next check.
	if u.RolesCheckedAt == nil || now.Sub(*u.RolesCheckedAt) >= RoleRecheck {
		if u, err = s.recheck(ctx, u); err != nil {
			return nil, err
		}
	}
	if u.Status != "active" {
		return nil, nil
	}
	if last == nil || now.Sub(*last) > time.Minute {
		if _, err := s.pool.Exec(ctx, `UPDATE personal_tokens SET last_used_at = $2 WHERE id = $1`, id, now); err != nil {
			return nil, err
		}
	}
	return &User{ID: u.ID, Login: u.Login, Name: u.Name, Role: Role(u.Role)}, nil
}

type PersonalTokenBody struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix" doc:"The first characters of the token, to recognise it"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  time.Time  `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	RevokedBy  string     `json:"revoked_by"`
	Expired    bool       `json:"expired" doc:"The token is past its expiry, by the clock of the server"`
}

type NewPersonalTokenBody struct {
	PersonalTokenBody
	Login string `json:"login" doc:"The user of the token"`
	Token string `json:"token" doc:"The token. Sayso shows it once and stores only its SHA-256."`
}

const personalTokenCols = `id::text, name, prefix, created_at, expires_at, last_used_at, revoked_at, coalesce(revoked_by, '')`

func (s *Service) scanPersonalToken(row pgx.Row) (PersonalTokenBody, error) {
	var b PersonalTokenBody
	err := row.Scan(&b.ID, &b.Name, &b.Prefix, &b.CreatedAt, &b.ExpiresAt, &b.LastUsedAt, &b.RevokedAt, &b.RevokedBy)
	b.Expired = !s.Now().Before(b.ExpiresAt)
	return b, err
}

// issuePersonalToken creates a token for the user in tx and writes the
// audit entry.
func (s *Service) issuePersonalToken(ctx context.Context, tx pgx.Tx, u *User, name, via string) (NewPersonalTokenBody, error) {
	raw, _, err := randomToken()
	if err != nil {
		return NewPersonalTokenBody{}, err
	}
	tok := PersonalTokenPrefix + raw
	id := uuid.Must(uuid.NewV7())
	now := s.Now()
	if _, err := tx.Exec(ctx, `INSERT INTO personal_tokens (id, user_id, name, token_hash, prefix, created_at, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		id, u.ID, name, hashToken(tok), tok[:len(PersonalTokenPrefix)+4], now, now.Add(PersonalTokenLifetime)); err != nil {
		return NewPersonalTokenBody{}, err
	}
	if err := audit.Write(ctx, tx, u.Actor(), "personal_token.create", u.Login, map[string]any{"id": id.String(), "name": name, "via": via}); err != nil {
		return NewPersonalTokenBody{}, err
	}
	b, err := s.scanPersonalToken(tx.QueryRow(ctx, `SELECT `+personalTokenCols+` FROM personal_tokens WHERE id = $1`, id))
	return NewPersonalTokenBody{PersonalTokenBody: b, Login: u.Login, Token: tok}, err
}

// sessionOnly refuses a request that authenticated with a personal token:
// a token cannot make more tokens.
func sessionOnly(ctx context.Context) error {
	if ByPersonalToken(ctx) {
		return huma.Error403Forbidden("a personal token cannot do this; sign in to the UI")
	}
	return nil
}

func tokenName(s string) (string, error) {
	name := strings.TrimSpace(s)
	if name == "" {
		return "", huma.Error422UnprocessableEntity("the name is empty")
	}
	return name, nil
}

// registerPersonalTokens adds the operations of the My tokens page and of
// the CLI sign-in.
func (s *Service) registerPersonalTokens(api huma.API) {
	tags := []string{"personal tokens"}
	huma.Register(api, huma.Operation{
		OperationID: "list-personal-tokens", Method: http.MethodGet, Path: "/personal-tokens", Tags: tags, Metadata: Op(Viewer),
		Summary: "List my personal tokens",
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body []PersonalTokenBody }, error) {
		rows, err := s.pool.Query(ctx, `SELECT `+personalTokenCols+` FROM personal_tokens WHERE user_id = $1 ORDER BY revoked_at IS NOT NULL, created_at DESC`, UserFrom(ctx).ID)
		if err != nil {
			return nil, err
		}
		out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (PersonalTokenBody, error) { return s.scanPersonalToken(r) })
		return &struct{ Body []PersonalTokenBody }{out}, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "create-personal-token", Method: http.MethodPost, Path: "/personal-tokens", Tags: tags, Metadata: Op(Viewer),
		DefaultStatus: http.StatusCreated, Summary: "Create a personal token",
	}, func(ctx context.Context, in *struct {
		Body struct {
			Name string `json:"name" minLength:"1" maxLength:"100" doc:"Where the token is used, for example the name of the machine"`
		}
	}) (*struct{ Body NewPersonalTokenBody }, error) {
		if err := sessionOnly(ctx); err != nil {
			return nil, err
		}
		name, err := tokenName(in.Body.Name)
		if err != nil {
			return nil, err
		}
		var out NewPersonalTokenBody
		err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			out, err = s.issuePersonalToken(ctx, tx, UserFrom(ctx), name, "ui")
			return err
		})
		return &struct{ Body NewPersonalTokenBody }{out}, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "revoke-personal-token", Method: http.MethodPost, Path: "/personal-tokens/{id}/revoke", Tags: tags, Metadata: Op(Viewer),
		Summary: "Revoke one of my personal tokens",
	}, func(ctx context.Context, in *struct {
		ID uuid.UUID `path:"id"`
	}) (*struct{ Body PersonalTokenBody }, error) {
		u := UserFrom(ctx)
		var out PersonalTokenBody
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			var name string
			err := tx.QueryRow(ctx, `UPDATE personal_tokens SET revoked_at = $3, revoked_by = $4 WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL RETURNING name`,
				in.ID, u.ID, s.Now(), u.Login).Scan(&name)
			if errors.Is(err, pgx.ErrNoRows) {
				return huma.Error404NotFound("you have no active token with this ID")
			}
			if err != nil {
				return err
			}
			if err := audit.Write(ctx, tx, u.Actor(), "personal_token.revoke", u.Login, map[string]any{"id": in.ID.String(), "name": name}); err != nil {
				return err
			}
			out, err = s.scanPersonalToken(tx.QueryRow(ctx, `SELECT `+personalTokenCols+` FROM personal_tokens WHERE id = $1`, in.ID))
			return err
		})
		return &struct{ Body PersonalTokenBody }{out}, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "authorize-cli", Method: http.MethodPost, Path: "/cli/authorizations", Tags: tags, Metadata: Op(Viewer),
		DefaultStatus: http.StatusCreated, Summary: "Approve a CLI sign-in",
		Description: "Returns a one-time code. The browser gives it to the CLI on its loopback port, and the CLI swaps it and its verifier for a personal token.",
	}, func(ctx context.Context, in *struct {
		Body struct {
			Name      string `json:"name" minLength:"1" maxLength:"100" doc:"The machine that asks"`
			Challenge string `json:"challenge" pattern:"^[A-Za-z0-9_-]{43}$" doc:"base64url of the SHA-256 of the verifier, without padding"`
		}
	}) (*struct {
		Body struct {
			Code string `json:"code"`
		}
	}, error) {
		if err := sessionOnly(ctx); err != nil {
			return nil, err
		}
		name, err := tokenName(in.Body.Name)
		if err != nil {
			return nil, err
		}
		code, hash, err := randomToken()
		if err != nil {
			return nil, err
		}
		now := s.Now()
		if _, err := s.pool.Exec(ctx, `INSERT INTO cli_authorizations (code_hash, user_id, name, challenge, created_at, expires_at) VALUES ($1, $2, $3, $4, $5, $6)`,
			hash, UserFrom(ctx).ID, name, in.Body.Challenge, now, now.Add(cliCodeLifetime)); err != nil {
			return nil, err
		}
		out := &struct {
			Body struct {
				Code string `json:"code"`
			}
		}{}
		out.Body.Code = code
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "exchange-cli-code", Method: http.MethodPost, Path: "/cli/token", Tags: tags, Metadata: PublicOp(),
		Summary: "Swap a CLI sign-in code for a personal token",
	}, func(ctx context.Context, in *struct {
		Body struct {
			Code     string `json:"code" minLength:"1" maxLength:"100"`
			Verifier string `json:"verifier" minLength:"43" maxLength:"128"`
		}
	}) (*struct{ Body NewPersonalTokenBody }, error) {
		var out NewPersonalTokenBody
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			var userID uuid.UUID
			var name, challenge string
			var expires time.Time
			// The code is used once, also when the verifier is wrong: a
			// guess burns the code.
			err := tx.QueryRow(ctx, `UPDATE cli_authorizations SET used_at = $2 WHERE code_hash = $1 AND used_at IS NULL RETURNING user_id, name, challenge, expires_at`,
				hashToken(in.Body.Code), s.Now()).Scan(&userID, &name, &challenge, &expires)
			if errors.Is(err, pgx.ErrNoRows) {
				return errBadCode
			}
			if err != nil {
				return err
			}
			sum := sha256.Sum256([]byte(in.Body.Verifier))
			if !s.Now().Before(expires) || subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) != 1 {
				return errBadCode
			}
			row, err := New(tx).UserByID(ctx, userID)
			if err != nil {
				return err
			}
			if row.Status != "active" {
				return errBadCode
			}
			out, err = s.issuePersonalToken(ctx, tx, &User{ID: row.ID, Login: row.Login, Name: row.Name, Role: Role(row.Role)}, name, "cli")
			return err
		})
		if errors.Is(err, errBadCode) {
			// The burned code stays burned.
			_, _ = s.pool.Exec(ctx, `UPDATE cli_authorizations SET used_at = coalesce(used_at, $2) WHERE code_hash = $1`, hashToken(in.Body.Code), s.Now())
			return nil, huma.Error400BadRequest("the code is not valid, was used or expired: run sayso login again")
		}
		return &struct{ Body NewPersonalTokenBody }{out}, err
	})
}

var errBadCode = errors.New("bad cli code")
