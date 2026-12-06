package main

import "net/http"

// Extensions: optional tabs that live in separate files and are not part of every build (for example a
// household-specific tab kept out of the public copy). An extension adds itself from an init() in its own .go file
// and ships its page script in web/; the page loads the scripts listed by /api/ext. Without extension files the
// list is empty and the viewer works as is.

type extension struct {
	Script   string                 // file in web/, loaded by the page
	Register func(*http.ServeMux)   // its API handlers
}

var extensions []extension

func registerExtensions(mux *http.ServeMux) {
	scripts := []string{}
	for _, e := range extensions {
		if e.Register != nil {
			e.Register(mux)
		}
		if e.Script != "" {
			scripts = append(scripts, e.Script)
		}
	}
	mux.HandleFunc("/api/ext", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, scripts) })
}
