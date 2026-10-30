// Package api is the HTTP surface of the recommendations module: the
// generated server for cmd/recommendations/api.yaml and the Handler that
// implements it — a viewer's own preference model, and the operator controls
// an experiment needs. Feeds are not served here; feed reaches the ranking
// through the port.
package api
