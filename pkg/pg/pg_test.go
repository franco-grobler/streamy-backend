package pg_test

import (
	"database/sql"
	"errors"
	"testing"
	"uuid"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/pg"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

func TestUUIDScanner(t *testing.T) {
	want := uuid.NewV7()

	for _, src := range []any{want.String(), []byte(want.String())} {
		var got uuid.UUID
		require.NoError(t, pg.UUID(&got).Scan(src))
		assert.Equal(t, want, got)
	}

	got := want
	require.NoError(t, pg.UUID(&got).Scan(nil))
	assert.Equal(t, uuid.Nil(), got)

	assert.Error(t, pg.UUID(&got).Scan(42))
	assert.Error(t, pg.UUID(&got).Scan("not-a-uuid"))
}

func TestNullUUIDScanner(t *testing.T) {
	want := uuid.NewV7()

	var got *uuid.UUID
	require.NoError(t, pg.NullUUID(&got).Scan(want.String()))
	require.NotNil(t, got)
	assert.Equal(t, want, *got)

	require.NoError(t, pg.NullUUID(&got).Scan(nil))
	assert.Nil(t, got)

	assert.Error(t, pg.NullUUID(&got).Scan("bad"))
}

func TestUUIDArrayScanner(t *testing.T) {
	a, b := uuid.NewV7(), uuid.NewV7()

	var got []uuid.UUID
	require.NoError(t, pg.UUIDArray(&got).Scan([]byte("{"+a.String()+","+b.String()+"}")))
	assert.Equal(t, []uuid.UUID{a, b}, got)

	assert.Error(t, pg.UUIDArray(&got).Scan([]byte("{bad}")))
	assert.Error(t, pg.UUIDArray(&got).Scan(42))
}

func TestUUIDsAndNullable(t *testing.T) {
	a := uuid.NewV7()

	v, err := pg.UUIDs([]uuid.UUID{a}).Value()
	require.NoError(t, err)
	assert.Equal(t, "{\""+a.String()+"\"}", v)

	assert.Nil(t, pg.Nullable(nil))
	assert.Equal(t, a.String(), pg.Nullable(&a))
}

func TestInTxAgainstDatabase(t *testing.T) {
	db := pgtest.New(t)
	db.MustExec(
		t,
		"create table parent (id int primary key); create table t (id uuid primary key, name text unique, parent int references parent(id))",
	)

	id := uuid.NewV7()
	require.NoError(t, pg.InTx(t.Context(), db.DB, func(tx *sql.Tx) error {
		_, err := tx.Exec("insert into t (id, name) values ($1, 'a')", id.String())
		return err
	}))

	var got uuid.UUID
	require.NoError(
		t,
		db.QueryRow("select id from t where id = any($1::uuid[])", pg.UUIDs([]uuid.UUID{id})).
			Scan(pg.UUID(&got)),
	)
	assert.Equal(t, id, got)

	boom := errors.New("boom")
	err := pg.InTx(t.Context(), db.DB, func(tx *sql.Tx) error {
		_, _ = tx.Exec("insert into t (id, name) values ($1, 'b')", uuid.NewV7().String())
		return boom
	})
	require.ErrorIs(t, err, boom)

	var n int
	require.NoError(t, db.QueryRow("select count(*) from t").Scan(&n))
	assert.Equal(t, 1, n, "the failed transaction rolled back")

	_, err = db.Exec("insert into t (id, name) values ($1, 'a')", uuid.NewV7().String())
	assert.True(t, pg.IsUniqueViolation(err))
	assert.True(t, pg.IsUniqueViolation(err, "t_name_key"))
	assert.False(t, pg.IsUniqueViolation(err, "other"))
	assert.False(t, pg.IsForeignKeyViolation(err))

	_, err = db.Exec("insert into t (id, parent) values ($1, 9)", uuid.NewV7().String())
	assert.True(t, pg.IsForeignKeyViolation(err))
	assert.False(t, pg.IsUniqueViolation(errors.New("plain")))

	assert.Panics(t, func() {
		_ = pg.InTx(t.Context(), db.DB, func(*sql.Tx) error { panic("x") })
	})
}

func TestIsTransient(t *testing.T) {
	assert.True(t, pg.IsTransient(&pq.Error{Code: "40P01"}), "deadlock victim")
	assert.True(t, pg.IsTransient(&pq.Error{Code: "40001"}), "serialisation failure")
	assert.False(t, pg.IsTransient(&pq.Error{Code: "23505"}))
	assert.False(t, pg.IsTransient(errors.New("plain")))
}
