package services_test

import (
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/video/videotest"
)

// A deletion the store keeps refusing is retried, counted, and given up on
// after a bound rather than retried forever.
func TestDeletionQueueGivesUp(t *testing.T) {
	e := videotest.New(t)
	_, err := e.DB.Exec(`insert into video.object_deletions (id, object_key) values ($1, $2)`,
		uuid.NewV7().String(), "../escape")
	require.NoError(t, err)

	for i := 1; i < 10; i++ {
		n, err := e.Service.SweepDeletions(t.Context())
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.Equal(t, i, e.Count(t, `select attempts from video.object_deletions`))
	}

	n, err := e.Service.SweepDeletions(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the tenth failure settles it")
	assert.Zero(t, e.Count(t, `select count(*) from video.object_deletions`))
}

func TestDeletionOfMissingObjectsSucceeds(t *testing.T) {
	e := videotest.New(t)
	_, err := e.DB.Exec(`insert into video.object_deletions (id, object_key, multipart_id)
		values ($1, 'source/x/original', null), ($2, 'source/y/original', 'gone')`,
		uuid.NewV7().String(), uuid.NewV7().String())
	require.NoError(t, err)

	n, err := e.Service.SweepDeletions(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}
