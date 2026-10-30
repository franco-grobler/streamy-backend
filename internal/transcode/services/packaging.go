package services

import (
	"bufio"
	"encoding/xml"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/franco-grobler/streamy-backend/internal/transcode/models"
)

// Variant is a variant playlist as packaging reads it: its initialisation
// segment and its media segments, in order.
type Variant struct {
	Init     string
	Segments []Segment
}

// Segment is one media segment.
type Segment struct {
	URI      string
	Duration float64
}

// Duration is the variant's total length.
func (v Variant) Duration() float64 {
	var d float64
	for _, s := range v.Segments {
		d += s.Duration
	}

	return d
}

// ParseVariant reads an HLS media playlist.
func ParseVariant(text string) (Variant, error) {
	var (
		v        Variant
		duration = -1.0
	)

	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			v.Init = hlsAttribute(line, "URI")
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			d, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return v, fmt.Errorf("variant playlist: bad duration %q", value)
			}
			duration = d
		case line == "" || strings.HasPrefix(line, "#"):
		default:
			if duration < 0 {
				return v, fmt.Errorf("variant playlist: segment %q has no duration", line)
			}
			v.Segments = append(v.Segments, Segment{URI: line, Duration: duration})
			duration = -1
		}
	}
	if len(v.Segments) == 0 {
		return v, fmt.Errorf("variant playlist has no segments")
	}

	return v, scanner.Err()
}

// hlsAttribute reads a quoted attribute from an HLS tag.
func hlsAttribute(line, name string) string {
	_, rest, ok := strings.Cut(line, name+`="`)
	if !ok {
		return ""
	}
	value, _, _ := strings.Cut(rest, `"`)

	return value
}

// MasterPlaylist is the HLS master playlist over renditions, each of whose
// variant playlists sits at <profile>/manifest.m3u8 beside it.
func MasterPlaylist(
	renditions []models.Rendition,
	averages map[string]int64,
	frameRate float64,
) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	for _, r := range renditions {
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d", r.BitrateBps)
		if avg := averages[r.Profile]; avg > 0 {
			fmt.Fprintf(&b, ",AVERAGE-BANDWIDTH=%d", avg)
		}
		fmt.Fprintf(&b, ",RESOLUTION=%dx%d,CODECS=%q", r.Width, r.Height, r.Codecs)
		if frameRate > 0 {
			fmt.Fprintf(&b, ",FRAME-RATE=%.3f", frameRate)
		}
		fmt.Fprintf(&b, "\n%s/manifest.m3u8\n", r.Profile)
	}

	return b.String()
}

type mpd struct {
	XMLName  xml.Name `xml:"MPD"`
	XMLNS    string   `xml:"xmlns,attr"`
	Profiles string   `xml:"profiles,attr"`
	Type     string   `xml:"type,attr"`
	Duration string   `xml:"mediaPresentationDuration,attr"`
	Buffer   string   `xml:"minBufferTime,attr"`
	Period   struct {
		ID         string `xml:"id,attr"`
		Start      string `xml:"start,attr"`
		Adaptation struct {
			ID           int    `xml:"id,attr"`
			ContentType  string `xml:"contentType,attr"`
			MimeType     string `xml:"mimeType,attr"`
			Alignment    bool   `xml:"segmentAlignment,attr"`
			StartWithSAP int    `xml:"startWithSAP,attr"`
			Reps         []rep  `xml:"Representation"`
		} `xml:"AdaptationSet"`
	} `xml:"Period"`
}

type rep struct {
	ID        string `xml:"id,attr"`
	Bandwidth int64  `xml:"bandwidth,attr"`
	Width     int    `xml:"width,attr"`
	Height    int    `xml:"height,attr"`
	Codecs    string `xml:"codecs,attr"`
	List      struct {
		Timescale int `xml:"timescale,attr"`
		Init      struct {
			Source string `xml:"sourceURL,attr"`
		} `xml:"Initialization"`
		Timeline struct {
			S []timelineEntry `xml:"S"`
		} `xml:"SegmentTimeline"`
		URLs []struct {
			Media string `xml:"media,attr"`
		} `xml:"SegmentURL"`
	} `xml:"SegmentList"`
}

type timelineEntry struct {
	D int64 `xml:"d,attr"`
	R int   `xml:"r,attr,omitempty"`
}

// DASHManifest is an MPD over the same fMP4 segments the HLS variants use,
// so the video is encoded once and packaged twice. Every URL in it is
// relative to the video's renditions prefix, which is what lets playback
// sign each one.
func DASHManifest(renditions []models.Rendition, variants map[string]Variant) string {
	var m mpd
	m.XMLNS = "urn:mpeg:dash:schema:mpd:2011"
	m.Profiles = "urn:mpeg:dash:profile:isoff-main:2011"
	m.Type = "static"
	m.Period.ID = "0"
	m.Period.Start = "PT0S"
	m.Period.Adaptation.ContentType = "video"
	m.Period.Adaptation.MimeType = "video/mp4"
	m.Period.Adaptation.Alignment = true
	m.Period.Adaptation.StartWithSAP = 1

	var longest, target float64
	for _, r := range renditions {
		v := variants[r.Profile]
		longest = math.Max(longest, v.Duration())

		var e rep
		e.ID, e.Bandwidth, e.Width, e.Height, e.Codecs = r.Profile, r.BitrateBps, r.Width, r.Height, r.Codecs
		e.List.Timescale = 1000
		e.List.Init.Source = r.Profile + "/" + v.Init
		for _, s := range v.Segments {
			target = math.Max(target, s.Duration)
			d := int64(math.Round(s.Duration * 1000))
			if n := len(e.List.Timeline.S); n > 0 && e.List.Timeline.S[n-1].D == d {
				e.List.Timeline.S[n-1].R++
			} else {
				e.List.Timeline.S = append(e.List.Timeline.S, timelineEntry{D: d})
			}
			e.List.URLs = append(e.List.URLs, struct {
				Media string `xml:"media,attr"`
			}{Media: r.Profile + "/" + s.URI})
		}
		m.Period.Adaptation.Reps = append(m.Period.Adaptation.Reps, e)
	}
	m.Duration = isoDuration(longest)
	m.Buffer = isoDuration(math.Max(target, 1))

	out, _ := xml.MarshalIndent(m, "", "  ")

	return xml.Header + string(out) + "\n"
}

func isoDuration(seconds float64) string {
	return "PT" + strconv.FormatFloat(seconds, 'f', 3, 64) + "S"
}
