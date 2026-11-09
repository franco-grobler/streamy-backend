package models_test

import (
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/video/models"
)

// legal is the lifecycle of docs/design/video.md, plus the two moves the
// module adds: an abandoned upload returns to draft, and any video may be
// deleted.
var legal = map[[2]models.Status]bool{
	{models.StatusDraft, models.StatusUploading}:     true,
	{models.StatusUploading, models.StatusUploaded}:  true,
	{models.StatusUploading, models.StatusDraft}:     true,
	{models.StatusUploaded, models.StatusProcessing}: true,
	{models.StatusUploaded, models.StatusFailed}:     true,
	{models.StatusProcessing, models.StatusReady}:    true,
	{models.StatusProcessing, models.StatusFailed}:   true,
	{models.StatusReady, models.StatusPublished}:     true,
	{models.StatusDraft, models.StatusDeleted}:       true,
	{models.StatusUploading, models.StatusDeleted}:   true,
	{models.StatusUploaded, models.StatusDeleted}:    true,
	{models.StatusProcessing, models.StatusDeleted}:  true,
	{models.StatusReady, models.StatusDeleted}:       true,
	{models.StatusPublished, models.StatusDeleted}:   true,
	{models.StatusFailed, models.StatusDeleted}:      true,
}

// Every pair of states is checked, so a transition added or removed by
// accident fails here.
func TestTransitionTable(t *testing.T) {
	for _, from := range models.Statuses {
		for _, to := range models.Statuses {
			want := legal[[2]models.Status{from, to}]
			t.Run(string(from)+"->"+string(to), func(t *testing.T) {
				assert.Equal(t, want, models.CanTransition(from, to))

				err := models.Transition(from, to)
				if want {
					assert.NoError(t, err)
					return
				}

				var illegal *models.IllegalTransitionError
				require.ErrorAs(t, err, &illegal)
				assert.Equal(t, from, illegal.From)
				assert.Equal(t, to, illegal.To)
				assert.Equal(t, "a "+string(from)+" video cannot become "+string(to), err.Error())
			})
		}
	}
}

func TestDeletedIsTerminal(t *testing.T) {
	for _, to := range models.Statuses {
		assert.False(t, models.CanTransition(models.StatusDeleted, to), to)
	}
}

func TestUnknownStates(t *testing.T) {
	assert.False(t, models.Status("archived").Valid())
	assert.False(t, models.CanTransition("archived", models.StatusDraft))
	assert.False(t, models.CanTransition(models.StatusDraft, "archived"))
	for _, s := range models.Statuses {
		assert.True(t, s.Valid(), s)
	}
}

func TestVisibleTo(t *testing.T) {
	owner, stranger := uuid.NewV7(), uuid.NewV7()

	cases := []struct {
		status     models.Status
		visibility models.Visibility
		viewer     *uuid.UUID
		want       bool
	}{
		{models.StatusPublished, models.VisibilityPublic, nil, true},
		{models.StatusPublished, models.VisibilityUnlisted, nil, true},
		{models.StatusPublished, models.VisibilityPrivate, nil, false},
		{models.StatusPublished, models.VisibilityPrivate, &stranger, false},
		{models.StatusPublished, models.VisibilityPrivate, &owner, true},
		{models.StatusReady, models.VisibilityPublic, &stranger, false},
		{models.StatusReady, models.VisibilityPublic, nil, false},
		{models.StatusDraft, models.VisibilityPrivate, &owner, true},
	}

	for _, c := range cases {
		v := &models.Video{OwnerID: owner, Status: c.status, Visibility: c.visibility}
		assert.Equal(t, c.want, v.VisibleTo(c.viewer), "%s %s", c.status, c.visibility)
	}
}

func TestRestrictedFor(t *testing.T) {
	owner, stranger := uuid.NewV7(), uuid.NewV7()
	flagged := &models.Video{OwnerID: owner, AgeRestricted: true}
	plain := &models.Video{OwnerID: owner}

	assert.True(t, flagged.RestrictedFor(&stranger), "a signed-in stranger's preference decides")
	assert.False(t, flagged.RestrictedFor(&owner), "an owner always sees their own")
	assert.False(t, flagged.RestrictedFor(nil), "an anonymous viewer has no preference")
	assert.False(t, plain.RestrictedFor(&stranger), "nothing to restrict")
}

func TestErrors(t *testing.T) {
	assert.Equal(t, "already there", models.Conflict("already %s", "there").Error())
	assert.Equal(t, "parts: part 2 missing", models.Invalid("parts", "part %d missing", 2).Error())
}
