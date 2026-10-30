// Package recommendations is the root of the recommendations module: its
// configuration and telemetry instruments. The module decides what order
// things go in — the viewer preference model, item features, co-visitation,
// trending, suppressions and the scoring pass — and returns identifiers and
// scores, never content. It consumes no port: everything it ranks on arrives
// in an event. See docs/design/recommendations.md.
package recommendations
