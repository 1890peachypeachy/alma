package server

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/yetone/alma/server-go/internal/localworker"
)

var errPrivateRoute = errors.New("private chat requires the isolated local Spark provider")

// Check persisted ownership independently of the caller's bot selection.
// A client override cannot release a private DM or a branch from the policy.
func (s *Server) privateChatModel(ctx context.Context, thread, explicit string) (string, error) {
	db := s.DB()
	id, err := privateOwner(ctx, db, thread, explicit)
	if err != nil || id == "" {
		return "", err
	}
	return privateSpark(ctx, db, id)
}

func privateOwner(ctx context.Context, db *sql.DB, thread, explicit string) (string, error) {
	if db == nil {
		return "", errPrivateRoute
	}
	explicit = strings.TrimLeft(strings.TrimSpace(explicit), "@")
	var id string
	err := db.QueryRowContext(ctx, `
		SELECT b.id FROM bots b LEFT JOIN chat_threads t ON t.id = ?
		WHERE b.slug = 'freud' COLLATE NOCASE AND (
			b.dm_thread_id = NULLIF(?, '') OR b.id = ? OR b.slug = ? COLLATE NOCASE OR
			EXISTS (SELECT 1 FROM json_each(NULLIF(t.metadata, '')) m
				WHERE m.key IN ('botDm','botChat','botRoutine','botLane','personalRun')
				AND m.type='object' AND (json_extract(m.value,'$.botId') = b.id
					OR json_extract(m.value,'$.slug') = b.slug COLLATE NOCASE))
		)`, thread, thread, explicit, explicit).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", errPrivateRoute
	}
	return id, nil
}

// The privacy boundary survives a missing/disabled policy and a changed
// provider row. Never substitute the tool model or a recent conversation.
func privateSpark(ctx context.Context, db *sql.DB, id string) (string, error) {
	c, err := localworker.Load()
	if err != nil || c == nil || !c.Enabled || c.Provider != "spark3-local" || !c.IsIsolated(localworker.Bot{ID: id, Slug: "freud"}) || db == nil {
		return "", errPrivateRoute
	}
	var base string
	if db.QueryRowContext(ctx, `SELECT base_url FROM providers WHERE id=? AND enabled=1 AND type='custom' AND COALESCE(key_routes,'') IN ('','[]')`, c.Provider).Scan(&base) != nil || strings.TrimRight(base, "/") != c.BaseURL {
		return "", errPrivateRoute
	}
	w, err := workerFinder.Discover(ctx, c)
	if err != nil {
		return "", err
	}
	return w.AlmaModel(), nil
}
