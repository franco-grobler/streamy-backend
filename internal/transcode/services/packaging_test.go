package services

import (
	"encoding/xml"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
)

const variantText = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:4
#EXT-X-PLAYLIST-TYPE:VOD
#EXT-X-MAP:URI="init.mp4"
#EXTINF:4.000000,
seg_00000.m4s
#EXTINF:4.000000,
seg_00001.m4s
#EXTINF:2.500000,
seg_00002.m4s
#EXT-X-ENDLIST
`

func TestParseVariant(t *testing.T) {
	v, err := ParseVariant(variantText)
	require.NoError(t, err)
	assert.Equal(t, "init.mp4", v.Init)
	assert.Equal(t, []Segment{
		{
			URI:      "seg_00000.m4s",
			Duration: 4,
		},
		{URI: "seg_00001.m4s", Duration: 4},
		{URI: "seg_00002.m4s", Duration: 2.5},
	}, v.Segments)
	assert.InDelta(t, 10.5, v.Duration(), 0.001)

	for name, text := range map[string]string{
		"empty":        "#EXTM3U\n",
		"bad duration": "#EXTINF:abc,\nseg.m4s\n",
		"no duration":  "seg.m4s\n",
	} {
		_, err := ParseVariant(text)
		assert.Error(t, err, name)
	}
	assert.Empty(t, hlsAttribute("#EXT-X-MAP:BYTERANGE=1", "URI"))
}

var renditions = []models.Rendition{
	{
		Profile:    "240p",
		Width:      426,
		Height:     240,
		BitrateBps: 394_000,
		Codecs:     "avc1.4d4015,mp4a.40.2",
	},
	{
		Profile:    "720p",
		Width:      1280,
		Height:     720,
		BitrateBps: 2_878_000,
		Codecs:     "avc1.4d401f,mp4a.40.2",
	},
}

func TestMasterPlaylist(t *testing.T) {
	master := MasterPlaylist(renditions, map[string]int64{"240p": 300_000}, 24)
	assert.Equal(t, `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-INDEPENDENT-SEGMENTS
#EXT-X-STREAM-INF:BANDWIDTH=394000,AVERAGE-BANDWIDTH=300000,RESOLUTION=426x240,CODECS="avc1.4d4015,mp4a.40.2",FRAME-RATE=24.000
240p/manifest.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2878000,RESOLUTION=1280x720,CODECS="avc1.4d401f,mp4a.40.2",FRAME-RATE=24.000
720p/manifest.m3u8
`, master)
	assert.NotContains(t, MasterPlaylist(renditions, nil, 0), "FRAME-RATE")
}

func TestDASHManifest(t *testing.T) {
	v, err := ParseVariant(variantText)
	require.NoError(t, err)

	text := DASHManifest(renditions, map[string]Variant{"240p": v, "720p": v})
	require.True(t, strings.HasPrefix(text, xml.Header))

	var doc mpd
	require.NoError(t, xml.Unmarshal([]byte(text), &doc))
	assert.Equal(t, "static", doc.Type)
	assert.Equal(t, "PT10.500S", doc.Duration)
	assert.Equal(t, "PT4.000S", doc.Buffer)
	reps := doc.Period.Adaptation.Reps
	require.Len(t, reps, 2)
	assert.Equal(t, "720p", reps[1].ID)
	assert.Equal(t, "240p/init.mp4", reps[0].List.Init.Source)
	assert.Equal(t, []timelineEntry{{D: 4000, R: 1}, {D: 2500}}, reps[0].List.Timeline.S)
	require.Len(t, reps[0].List.URLs, 3)
	assert.Equal(t, "240p/seg_00002.m4s", reps[0].List.URLs[2].Media)
}
