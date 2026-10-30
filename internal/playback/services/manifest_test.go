package services

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/franco-grobler/streamy-backend/pkg/blob"
)

const master = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-INDEPENDENT-SEGMENTS
#EXT-X-STREAM-INF:BANDWIDTH=400000,RESOLUTION=426x240,CODECS="avc1.4d4015,mp4a.40.2"
240p/manifest.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2800000,RESOLUTION=1280x720,CODECS="avc1.4d401f,mp4a.40.2"
720p/manifest.m3u8
`

const variant = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-TARGETDURATION:4
#EXT-X-PLAYLIST-TYPE:VOD
#EXT-X-MAP:URI="init.mp4"
#EXTINF:4.000000,
seg_00000.m4s

#EXTINF:4.000000,
seg_00001.m4s
#EXTINF:2.000000,
seg_00002.m4s
#EXT-X-ENDLIST
`

const mpdText = `<?xml version="1.0" encoding="UTF-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static">
  <Period id="0">
    <AdaptationSet id="0" mimeType="video/mp4">
      <Representation id="240p" bandwidth="400000">
        <SegmentList timescale="1000">
          <Initialization sourceURL="240p/init.mp4"></Initialization>
          <SegmentURL media="240p/seg_00000.m4s"></SegmentURL>
          <SegmentURL media="240p/seg_00001.m4s"></SegmentURL>
        </SegmentList>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>
`

func localSigner(t *testing.T) (*blob.Local, Signer) {
	t.Helper()
	store, err := blob.NewLocal(t.TempDir(), "http://blob.test", []byte("secret"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	return store, func(ctx context.Context, key string) (string, error) {
		return store.Presign(ctx, key, blob.OpGet, time.Minute)
	}
}

func TestRewriteMasterPointsVariantsBackAtTheEndpoint(t *testing.T) {
	out := RewriteMaster(master)
	assert.Contains(t, out, "\nmanifest.m3u8?rendition=240p\n")
	assert.Contains(t, out, "\nmanifest.m3u8?rendition=720p\n")
	assert.NotContains(t, out, "240p/manifest.m3u8")
	assert.Contains(t, out, `CODECS="avc1.4d4015,mp4a.40.2"`, "tags are kept")
	assert.Equal(t, []string{"240p", "720p"}, Profiles(master))
}

func TestRewriteVariantSignsEverySegment(t *testing.T) {
	_, sign := localSigner(t)
	out, err := RewriteVariant(context.Background(), variant, "renditions/v/240p/", sign)
	require.NoError(t, err)

	var uris int
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		uris++
		assert.True(t, strings.HasPrefix(line, "http://blob.test/renditions/v/240p/seg_"), line)
		assert.Contains(t, line, "signature=")
		assert.Contains(t, line, "expires=")
	}
	assert.Equal(t, 3, uris)
	assert.Contains(t, out, `#EXT-X-MAP:URI="http://blob.test/renditions/v/240p/init.mp4?`)
	assert.NotContains(t, out, `URI="init.mp4"`)
	assert.Contains(t, out, "#EXT-X-ENDLIST")

	_, err = RewriteVariant(
		context.Background(),
		variant,
		"p/",
		func(context.Context, string) (string, error) {
			return "", errors.New("store down")
		},
	)
	require.Error(t, err)
}

func TestRewriteMPDSignsEveryURL(t *testing.T) {
	_, sign := localSigner(t)
	out, err := RewriteMPD(context.Background(), mpdText, "renditions/v/", sign)
	require.NoError(t, err)

	assert.Equal(t, 3, strings.Count(out, "signature="))
	assert.Contains(t, out, `sourceURL="http://blob.test/renditions/v/240p/init.mp4?`)
	assert.Contains(t, out, `media="http://blob.test/renditions/v/240p/seg_00001.m4s?`)
	assert.Contains(t, out, "&amp;", "query separators are escaped for XML")
	assert.NotContains(t, out, `media="240p/`)

	_, err = RewriteMPD(
		context.Background(),
		mpdText,
		"p/",
		func(context.Context, string) (string, error) {
			return "", errors.New("store down")
		},
	)
	require.Error(t, err)
}
