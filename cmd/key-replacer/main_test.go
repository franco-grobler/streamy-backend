package main

import (
	"testing"
	"time"

	"github.com/spf13/afero"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	keyreplacer "github.com/franco-grobler/streamy-backend/internal/key-replacer"
)

func TestUntilDue(t *testing.T) {
	fileSystem := afero.NewMemMapFs()
	now := time.Now()

	assert.Zero(t, untilDue(fileSystem, "keys", now), "with no key, one is written at once")

	require.NoError(t, keyreplacer.WritePrivateKey(fileSystem, "keys"))
	written, ok := keyreplacer.NewestKeyWritten(fileSystem, "keys")
	require.True(t, ok)

	assert.Equal(t, interval, untilDue(fileSystem, "keys", written),
		"a restart right after a rotation waits a whole interval")
	assert.Zero(t, untilDue(fileSystem, "keys", written.Add(interval+time.Hour)),
		"an overdue key is replaced at once")
}
