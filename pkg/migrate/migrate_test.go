package migrate_test

import (
	"sync"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/migrate"
	"github.com/franco-grobler/streamy-backend/pkg/pg/pgtest"
)

func module() migrate.Module {
	return migrate.Module{Schema: "demo", FS: fstest.MapFS{
		"20260101000000_init.sql":   {Data: []byte("create table demo.a (id int primary key);")},
		"20260102000000_second.sql": {Data: []byte("insert into demo.a values (1);")},
		"atlas.sum":                 {Data: []byte("ignored")},
	}}
}

func TestApplyRunsPendingOnceInOrder(t *testing.T) {
	db := pgtest.New(t)
	m := module()

	pending, err := migrate.Pending(t.Context(), db.DB, m)
	require.NoError(t, err)
	assert.Equal(t, []string{"20260101000000_init.sql", "20260102000000_second.sql"}, pending)

	applied, err := migrate.Apply(t.Context(), db.DB, m)
	require.NoError(t, err)
	assert.Equal(t, pending, applied)

	applied, err = migrate.Apply(t.Context(), db.DB, m)
	require.NoError(t, err)
	assert.Empty(t, applied, "a second run applies nothing")

	var n int
	require.NoError(t, db.QueryRow("select count(*) from demo.a").Scan(&n))
	assert.Equal(t, 1, n)
}

func TestApplyIsSerialised(t *testing.T) {
	db := pgtest.New(t)
	m := module()

	var wg sync.WaitGroup
	results := make([][]string, 4)
	errs := make([]error, 4)
	for i := range 4 {
		wg.Go(func() { results[i], errs[i] = migrate.Apply(t.Context(), db.DB, m) })
	}
	wg.Wait()

	total := 0
	for i := range 4 {
		require.NoError(t, errs[i])
		total += len(results[i])
	}
	assert.Equal(t, 2, total, "each migration ran exactly once across concurrent callers")
}

func TestApplyRollsBackAFailedMigration(t *testing.T) {
	db := pgtest.New(t)
	m := migrate.Module{Schema: "demo", FS: fstest.MapFS{
		"1_ok.sql":  {Data: []byte("create table demo.a (id int);")},
		"2_bad.sql": {Data: []byte("create table demo.b (id int); select nonsense from nowhere;")},
	}}

	_, err := migrate.Apply(t.Context(), db.DB, m)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "2_bad.sql")

	pending, err := migrate.Pending(t.Context(), db.DB, m)
	require.NoError(t, err)
	assert.Equal(t, []string{"2_bad.sql"}, pending)

	var exists bool
	require.NoError(t, db.QueryRow("select to_regclass('demo.b') is not null").Scan(&exists))
	assert.False(t, exists, "the failed migration left nothing behind")
}

func TestRejectsUnsafeSchema(t *testing.T) {
	db := pgtest.New(t)

	_, err := migrate.Apply(
		t.Context(),
		db.DB,
		migrate.Module{Schema: "x; drop", FS: fstest.MapFS{}},
	)
	assert.Error(t, err)
	_, err = migrate.Pending(t.Context(), db.DB, migrate.Module{Schema: "", FS: fstest.MapFS{}})
	assert.Error(t, err)
}
