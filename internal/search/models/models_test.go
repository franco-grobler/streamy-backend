package models_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/franco-grobler/streamy-backend/internal/search/models"
)

func TestVideoFiltered(t *testing.T) {
	assert.False(
		t,
		models.Query{Text: "x", Types: []models.EntityType{models.TypeChannel}}.VideoFiltered(),
	)

	now := time.Now()
	n := int32(1)
	yes := true
	for _, q := range []models.Query{
		{UploadedAfter: &now},
		{UploadedBefore: &now},
		{MinDuration: &n},
		{MaxDuration: &n},
		{HasCaptions: &yes},
		{MinResolution: &n},
	} {
		assert.True(t, q.VideoFiltered(), "%+v", q)
	}
}
