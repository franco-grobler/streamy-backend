package pg

// Protocol is added to every connection string the builds open. With
// binary_parameters, lib/pq sends a query with its arguments in one round
// trip; without it, it first asks the server to prepare the statement and
// waits for its description, so every query with arguments costs two round
// trips and two parses. []byte arguments then travel in binary format, so
// JSON goes to json and jsonb parameters through JSON.
const Protocol = "binary_parameters=yes"
