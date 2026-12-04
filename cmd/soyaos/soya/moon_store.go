package main

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase"
	"github.com/soyaos/soyaos/pkg/store"
)

type moonStore struct {
	app *pocketbase.PocketBase
}

func openMoonStore(ctx context.Context, dir string) (*moonStore, error) {
	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: filepath.Join(dir, "pb_data")})
	if err := app.Bootstrap(); err != nil {
		_ = app.ResetBootstrapState()
		return nil, err
	}
	s := &moonStore{app: app}
	_, err := s.query(ctx, `CREATE TABLE IF NOT EXISTS soya_kv (
		namespace TEXT NOT NULL, key TEXT NOT NULL, value BLOB NOT NULL,
		PRIMARY KEY(namespace, key)
	) WITHOUT ROWID`, nil).Execute()
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *moonStore) query(ctx context.Context, statement string, args dbx.Params) *dbx.Query {
	return s.app.DB().NewQuery(statement).Bind(args).WithContext(ctx)
}

func (s *moonStore) Get(ctx context.Context, namespace string, key []byte) ([]byte, error) {
	var value []byte
	err := s.query(ctx, "SELECT value FROM soya_kv WHERE namespace={:namespace} AND key={:key}", dbx.Params{
		"namespace": namespace, "key": hex.EncodeToString(key),
	}).Row(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, store.ErrNotFound
	}
	return value, err
}

func (s *moonStore) Put(ctx context.Context, namespace string, key, value []byte) error {
	if value == nil {
		value = []byte{}
	}
	_, err := s.query(ctx, `INSERT INTO soya_kv(namespace, key, value) VALUES ({:namespace}, {:key}, {:value})
		ON CONFLICT(namespace, key) DO UPDATE SET value=excluded.value`, dbx.Params{
		"namespace": namespace, "key": hex.EncodeToString(key), "value": value,
	}).Execute()
	return err
}

func (s *moonStore) Delete(ctx context.Context, namespace string, key []byte) error {
	_, err := s.query(ctx, "DELETE FROM soya_kv WHERE namespace={:namespace} AND key={:key}", dbx.Params{
		"namespace": namespace, "key": hex.EncodeToString(key),
	}).Execute()
	return err
}

func (s *moonStore) List(ctx context.Context, namespace string, prefix []byte) ([]store.Pair, error) {
	var rows []struct {
		Key   string `db:"key"`
		Value []byte `db:"value"`
	}
	p := hex.EncodeToString(prefix)
	err := s.query(ctx, `SELECT key, value FROM soya_kv
		WHERE namespace={:namespace} AND key >= {:prefix} AND key < {:end} ORDER BY key`, dbx.Params{
		"namespace": namespace, "prefix": p, "end": p + "g",
	}).All(&rows)
	if err != nil {
		return nil, err
	}
	result := make([]store.Pair, 0, len(rows))
	for _, row := range rows {
		key, err := hex.DecodeString(row.Key)
		if err != nil {
			return nil, err
		}
		result = append(result, store.Pair{Key: key, Value: row.Value})
	}
	return result, nil
}

func (s *moonStore) Close() error {
	return s.app.ResetBootstrapState()
}
