package services

import (
	"context"
	"encoding/xml"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// Signer signs one object key for GET.
type Signer func(ctx context.Context, key string) (string, error)

// RenditionQuery names the query parameter a variant playlist is requested
// by: the master playlist points each variant back at the manifest endpoint,
// so that the variant too is access-checked and has its segments signed.
const RenditionQuery = "rendition"

// RewriteMaster points each variant of an HLS master playlist at this
// module's manifest endpoint, which serves it with signed segments. The
// variant URI is relative, so it resolves against wherever the master was
// fetched from.
func RewriteMaster(text string) string {
	var b strings.Builder
	for line := range strings.Lines(text) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			b.WriteString(line)
			continue
		}

		profile, _, _ := strings.Cut(trimmed, "/")
		b.WriteString("manifest.m3u8?" + RenditionQuery + "=" + url.QueryEscape(profile) + "\n")
	}

	return b.String()
}

// Profiles lists the variants a master playlist names.
func Profiles(master string) []string {
	var out []string
	for line := range strings.Lines(master) {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			profile, _, _ := strings.Cut(trimmed, "/")
			out = append(out, profile)
		}
	}

	return out
}

var uriAttribute = regexp.MustCompile(`URI="([^"]*)"`)

// RewriteVariant signs every URI in an HLS media playlist: each segment
// line, and every URI attribute such as the EXT-X-MAP initialisation
// segment. URIs are resolved against prefix, the variant's key prefix.
func RewriteVariant(ctx context.Context, text, prefix string, sign Signer) (string, error) {
	var (
		b    strings.Builder
		fail error
	)
	signed := func(uri string) string {
		if fail != nil {
			return ""
		}
		u, err := sign(ctx, prefix+uri)
		if err != nil {
			fail = err
		}

		return u
	}

	for line := range strings.Lines(text) {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			b.WriteString(line)
		case strings.HasPrefix(trimmed, "#"):
			b.WriteString(uriAttribute.ReplaceAllStringFunc(line, func(m string) string {
				return `URI="` + signed(uriAttribute.FindStringSubmatch(m)[1]) + `"`
			}))
		default:
			b.WriteString(signed(trimmed) + "\n")
		}
	}
	if fail != nil {
		return "", fmt.Errorf("sign variant: %w", fail)
	}

	return b.String(), nil
}

var mpdURL = regexp.MustCompile(`(sourceURL|media)="([^"]*)"`)

// RewriteMPD signs every segment and initialisation URL in an MPD, which
// transcode writes relative to the video's renditions prefix.
func RewriteMPD(ctx context.Context, text, prefix string, sign Signer) (string, error) {
	var fail error
	out := mpdURL.ReplaceAllStringFunc(text, func(m string) string {
		parts := mpdURL.FindStringSubmatch(m)
		if fail != nil {
			return m
		}
		u, err := sign(ctx, prefix+parts[2])
		if err != nil {
			fail = err
			return m
		}

		var escaped strings.Builder
		_ = xml.EscapeText(&escaped, []byte(u))

		return parts[1] + `="` + escaped.String() + `"`
	})
	if fail != nil {
		return "", fmt.Errorf("sign MPD: %w", fail)
	}

	return out, nil
}
