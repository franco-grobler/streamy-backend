package services

import (
	"testing"
	"uuid"

	"github.com/stretchr/testify/assert"

	"github.com/franco-grobler/streamy-backend/internal/playback/models"
)

func TestLockOrderSortsEveryLockedTable(t *testing.T) {
	a, b, c := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	batch := models.Batch{
		Sessions: []models.SessionRecord{{ID: c}, {ID: a}, {ID: b}},
		Positions: []models.ResumePosition{
			{ViewerID: b, VideoID: a}, {ViewerID: a, VideoID: c}, {ViewerID: a, VideoID: b},
		},
		Views: []models.View{
			{Session: models.SessionRecord{ClientID: "z", VideoID: a}},
			{Session: models.SessionRecord{ClientID: "a", VideoID: c}},
			{Session: models.SessionRecord{ClientID: "a", VideoID: b}},
		},
	}

	lockOrder(batch)

	assert.Equal(t, []uuid.UUID{a, b, c}, []uuid.UUID{
		batch.Sessions[0].ID, batch.Sessions[1].ID, batch.Sessions[2].ID,
	})
	assert.Equal(t, []models.ResumePosition{
		{ViewerID: a, VideoID: b}, {ViewerID: a, VideoID: c}, {ViewerID: b, VideoID: a},
	}, batch.Positions)
	keys := make([]string, len(batch.Views))
	for i, v := range batch.Views {
		keys[i] = v.Session.ViewerKey() + "/" + v.Session.VideoID.String()
	}
	assert.IsIncreasing(t, keys, "views are written in viewer-key, then video, order")
}
