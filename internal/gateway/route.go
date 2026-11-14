package gateway

// Route is one pattern of the public API and the module that serves it.
type Route struct {
	// Pattern is the http.ServeMux pattern the module's generated server
	// registers, method included.
	Pattern string
	// Module is the module that registers it.
	Module string
}
