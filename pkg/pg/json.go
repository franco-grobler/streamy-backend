package pg

// JSON passes encoded JSON to a json or jsonb parameter as text. With
// binary_parameters (Protocol), lib/pq sends a []byte argument in binary
// format, which jsonb reads as its own binary encoding and rejects.
func JSON(encoded []byte) string { return string(encoded) }
