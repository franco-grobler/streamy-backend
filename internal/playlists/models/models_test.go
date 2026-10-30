package models_test

import (
	"errors"
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"

	"github.com/franco-grobler/streamy-backend/internal/playlists/models"
)

func TestKinds(t *testing.T) {
	assert.False(t, models.KindUser.System())
	assert.True(t, models.KindWatchLater.System())
	assert.True(t, models.KindLiked.System())

	assert.Equal(t, "Watch later", models.KindWatchLater.Title())
	assert.Equal(t, "Liked videos", models.KindLiked.Title())
	assert.Empty(t, models.KindUser.Title())
}

func TestVisibleTo(t *testing.T) {
	owner, stranger := uuid.NewV7(), uuid.NewV7()

	for _, c := range []struct {
		visibility models.Visibility
		viewer     *uuid.UUID
		want       bool
	}{
		{models.VisibilityPublic, nil, true},
		{models.VisibilityUnlisted, nil, true},
		{models.VisibilityUnlisted, &stranger, true},
		{models.VisibilityPrivate, nil, false},
		{models.VisibilityPrivate, &stranger, false},
		{models.VisibilityPrivate, &owner, true},
	} {
		p := &models.Playlist{OwnerID: owner, Visibility: c.visibility}
		assert.Equal(t, c.want, p.VisibleTo(c.viewer), "%s", c.visibility)
	}
}

func TestErrors(t *testing.T) {
	assert.Equal(t, "already there", models.Conflict("already %s", "there").Error())
	assert.True(t, errors.Is(models.ErrNoVideo, models.ErrNotFound),
		"a missing video is a kind of not found")
}
