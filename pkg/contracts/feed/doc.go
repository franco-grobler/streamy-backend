// Package feed is the published contract of the feed module, and it is empty.
//
// feed provides no port and publishes no event: a feed is derived from a
// ranking it did not compute and content it does not own, and nothing
// downstream depends on it. The package exists so that the contract tree has
// one entry per module, and so that the absence is a recorded decision rather
// than an omission. A port or event added later starts as feed.proto here,
// under the proto package streamy.feed.
package feed
