package api

import (
	"encoding/json"
	"io"
	"net/http"
)

// Serializer defines the interface that request body types must implement.
type Serializer interface {
	validate() error
}

// ParseBody redads and parses the request body into the provided serializer type.
func ParseBody[T Serializer](w http.ResponseWriter, r *http.Request, serlizer T) error {
	bodyBytes, err := io.ReadAll(r.Body)
	defer func() { _ = r.Body.Close() }()
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("could not bind request body"))
		return err
	}

	err = json.Unmarshal(bodyBytes, &serlizer)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte("could not bind request body"))
		return err
	}

	return serlizer.validate()
}
