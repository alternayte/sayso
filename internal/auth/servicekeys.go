package auth

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/alternayte/sayso/internal/audit"
)

// ServiceKeyPrefix starts every service key, so the redactor and the
// middleware know one (issue #38).
const ServiceKeyPrefix = "sayso_sk_"

// ServiceKey is the program that a request authenticates as. A key is not
// a user and has no role: it can call only the operations that ServiceOp
// marks.
type ServiceKey struct {
	ID   uuid.UUID
	Name string
	// RepositoryIDs limits the key; empty covers every repository.
	RepositoryIDs []uuid.UUID
}

// Allows reports whether the key covers the repository.
func (k *ServiceKey) Allows(repoID uuid.UUID) bool {
	return len(k.RepositoryIDs) == 0 || slices.Contains(k.RepositoryIDs, repoID)
}

func (k *ServiceKey) Actor() audit.Actor {
	return audit.Actor{Kind: "service_key", Login: k.Name}
}

const serviceKeyKey ctxKey = 100

// ServiceKeyFrom returns the service key of the request, or nil.
func ServiceKeyFrom(ctx context.Context) *ServiceKey {
	k, _ := ctx.Value(serviceKeyKey).(*ServiceKey)
	return k
}

func WithServiceKey(ctx context.Context, k *ServiceKey) context.Context {
	return context.WithValue(ctx, serviceKeyKey, k)
}

// ActorFrom returns the audit actor of the request: the signed-in user or
// the service key.
func ActorFrom(ctx context.Context) audit.Actor {
	if u := UserFrom(ctx); u != nil {
		return u.Actor()
	}
	if k := ServiceKeyFrom(ctx); k != nil {
		return k.Actor()
	}
	return audit.System
}

// ServiceOp is metadata for an operation that a service key may call. A
// signed-in user needs at least min.
func ServiceOp(min Role) map[string]any {
	return map[string]any{"access": string(min), "service": true}
}

// bearerServiceKey returns the service key in the Authorization header, or
// "" when the header holds none.
func bearerServiceKey(r *http.Request) string {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(tok, ServiceKeyPrefix) {
		return ""
	}
	return strings.TrimSpace(tok)
}

// serviceKey finds an active key by its value and records its use. It
// returns nil for an unknown or revoked key.
func (s *Service) serviceKey(ctx context.Context, tok string) (*ServiceKey, error) {
	k := &ServiceKey{}
	var last *time.Time
	err := s.pool.QueryRow(ctx, `SELECT id, name, repository_ids, last_used_at FROM service_keys WHERE key_hash = $1 AND revoked_at IS NULL`, hashToken(tok)).
		Scan(&k.ID, &k.Name, &k.RepositoryIDs, &last)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The last use is information: one write a minute is enough, and a
	// program that polls does not lock the row on each request.
	if now := s.Now(); last == nil || now.Sub(*last) > time.Minute {
		if _, err := s.pool.Exec(ctx, `UPDATE service_keys SET last_used_at = $2 WHERE id = $1`, k.ID, now); err != nil {
			return nil, err
		}
	}
	return k, nil
}

type ServiceKeyBody struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Prefix       string     `json:"prefix" doc:"The first characters of the key, to recognise it"`
	Repositories []string   `json:"repositories" doc:"The repositories that the key covers; empty for every repository"`
	CreatedBy    string     `json:"created_by"`
	CreatedAt    time.Time  `json:"created_at"`
	LastUsedAt   *time.Time `json:"last_used_at"`
	RevokedAt    *time.Time `json:"revoked_at"`
	RevokedBy    string     `json:"revoked_by"`
}

type NewServiceKeyBody struct {
	ServiceKeyBody
	Key string `json:"key" doc:"The key. Sayso shows it once and stores only its SHA-256."`
}

const serviceKeyCols = `id::text, name, prefix, ARRAY(SELECT full_name FROM repositories WHERE id = ANY(service_keys.repository_ids) ORDER BY full_name),
	created_by, created_at, last_used_at, revoked_at, coalesce(revoked_by, '')`

func scanServiceKey(row pgx.Row) (ServiceKeyBody, error) {
	var b ServiceKeyBody
	err := row.Scan(&b.ID, &b.Name, &b.Prefix, &b.Repositories, &b.CreatedBy, &b.CreatedAt, &b.LastUsedAt, &b.RevokedAt, &b.RevokedBy)
	return b, err
}

func (s *Service) serviceKeyBody(ctx context.Context, id uuid.UUID) (ServiceKeyBody, error) {
	return scanServiceKey(s.pool.QueryRow(ctx, `SELECT `+serviceKeyCols+` FROM service_keys WHERE id = $1`, id))
}

// registerServiceKeys adds the admin operations that create, list and
// revoke service keys.
func (s *Service) registerServiceKeys(api huma.API) {
	tags := []string{"service keys"}
	huma.Register(api, huma.Operation{
		OperationID: "list-service-keys", Method: http.MethodGet, Path: "/service-keys", Tags: tags, Metadata: Op(Admin),
	}, func(ctx context.Context, _ *struct{}) (*struct{ Body []ServiceKeyBody }, error) {
		rows, err := s.pool.Query(ctx, `SELECT `+serviceKeyCols+` FROM service_keys ORDER BY revoked_at IS NOT NULL, created_at DESC`)
		if err != nil {
			return nil, err
		}
		out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ServiceKeyBody, error) { return scanServiceKey(r) })
		if err != nil {
			return nil, err
		}
		return &struct{ Body []ServiceKeyBody }{out}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "create-service-key", Method: http.MethodPost, Path: "/service-keys", Tags: tags, Metadata: Op(Admin),
		DefaultStatus: http.StatusCreated,
	}, func(ctx context.Context, in *struct {
		Body struct {
			Name         string   `json:"name" minLength:"1" maxLength:"100" doc:"Who uses the key, for example the name of the program"`
			Repositories []string `json:"repositories,omitempty" maxItems:"500" doc:"owner/name of each repository that the key covers; empty or absent for every repository"`
		}
	}) (*struct{ Body NewServiceKeyBody }, error) {
		name := strings.TrimSpace(in.Body.Name)
		if name == "" {
			return nil, huma.Error422UnprocessableEntity("the name is empty")
		}
		raw, _, err := randomToken()
		if err != nil {
			return nil, err
		}
		key := ServiceKeyPrefix + raw
		id := uuid.Must(uuid.NewV7())
		actor := ActorFrom(ctx)
		err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			var taken bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM service_keys WHERE lower(name) = lower($1) AND revoked_at IS NULL)`, name).Scan(&taken); err != nil {
				return err
			}
			if taken {
				return huma.Error409Conflict("an active key has this name")
			}
			// One query checks the whole list: each name must be a
			// repository that Sayso serves now.
			names := make([]string, 0, len(in.Body.Repositories))
			for _, r := range in.Body.Repositories {
				names = append(names, strings.ToLower(strings.TrimSpace(r)))
			}
			rows, err := tx.Query(ctx, `SELECT n, r.id FROM (SELECT DISTINCT unnest($1::text[]) AS n) x
				LEFT JOIN repositories r ON lower(r.full_name) = x.n AND r.removed_at IS NULL ORDER BY n`, names)
			if err != nil {
				return err
			}
			type known struct {
				Name string
				ID   *uuid.UUID
			}
			found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[known])
			if err != nil {
				return err
			}
			repos := []uuid.UUID{}
			for _, k := range found {
				if k.ID == nil {
					return huma.Error422UnprocessableEntity("Sayso does not know the repository " + k.Name)
				}
				repos = append(repos, *k.ID)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO service_keys (id, name, key_hash, prefix, repository_ids, created_by, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				id, name, hashToken(key), key[:len(ServiceKeyPrefix)+4], repos, actor.Login, s.Now()); err != nil {
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "service_keys_active_name" {
					return huma.Error409Conflict("an active key has this name")
				}
				return err
			}
			return audit.Write(ctx, tx, actor, "service_key.create", name, map[string]any{"id": id.String(), "repositories": names})
		})
		if err != nil {
			return nil, err
		}
		b, err := s.serviceKeyBody(ctx, id)
		return &struct{ Body NewServiceKeyBody }{NewServiceKeyBody{ServiceKeyBody: b, Key: key}}, err
	})

	huma.Register(api, huma.Operation{
		OperationID: "revoke-service-key", Method: http.MethodPost, Path: "/service-keys/{id}/revoke", Tags: tags, Metadata: Op(Admin),
	}, func(ctx context.Context, in *struct {
		ID uuid.UUID `path:"id"`
	}) (*struct{ Body ServiceKeyBody }, error) {
		actor := ActorFrom(ctx)
		err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			var name string
			err := tx.QueryRow(ctx, `UPDATE service_keys SET revoked_at = $2, revoked_by = $3 WHERE id = $1 AND revoked_at IS NULL RETURNING name`,
				in.ID, s.Now(), actor.Login).Scan(&name)
			if errors.Is(err, pgx.ErrNoRows) {
				return huma.Error404NotFound("no active key has this ID")
			}
			if err != nil {
				return err
			}
			return audit.Write(ctx, tx, actor, "service_key.revoke", name, map[string]any{"id": in.ID.String()})
		})
		if err != nil {
			return nil, err
		}
		b, err := s.serviceKeyBody(ctx, in.ID)
		return &struct{ Body ServiceKeyBody }{b}, err
	})
}
