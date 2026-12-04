package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"mime"
	"net/http"
	"regexp"
)

// Server exposes the Store over HTTP.
type Server struct {
	store Store
	mux   *http.ServeMux
}

func NewServer(store Store) *Server {
	s := &Server{store: store, mux: http.NewServeMux()}
	// Go 1.22+ ServeMux matches "METHOD /path/{param}" patterns and
	// automatically answers 405 Method Not Allowed for other verbs.
	s.mux.HandleFunc("GET /health", s.health)
	s.mux.HandleFunc("GET /items", s.getItems)
	s.mux.HandleFunc("GET /items/{id}", s.getItemByPath)
	s.mux.HandleFunc("POST /items", s.createItem)
	s.mux.HandleFunc("PUT /items/{id}", s.updateItem)
	s.mux.HandleFunc("DELETE /items/{id}", s.deleteItem)
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

// ids become DynamoDB keys and S3 object names, so keep them simple.
var validID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

const idRule = "id must be 1-64 characters: letters, digits, '-' or '_'"

// GET /health -> 200
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// GET /items         -> 200 list of all items
// GET /items?id=<id> -> 200 item | 400 bad parameters | 404 not found
func (s *Server) getItems(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if len(q) == 0 {
		items, err := s.store.List(r.Context())
		if err != nil {
			internalError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, items)
		return
	}
	for name := range q {
		if name != "id" {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("unsupported query parameter %q (only \"id\" is allowed)", name))
			return
		}
	}
	if len(q["id"]) != 1 {
		writeError(w, http.StatusBadRequest, "id must be given exactly once")
		return
	}
	s.respondWithItem(w, r, q.Get("id"))
}

// GET /items/{id} -> 200 | 400 | 404
func (s *Server) getItemByPath(w http.ResponseWriter, r *http.Request) {
	s.respondWithItem(w, r, r.PathValue("id"))
}

func (s *Server) respondWithItem(w http.ResponseWriter, r *http.Request, id string) {
	if !validID.MatchString(id) {
		writeError(w, http.StatusBadRequest, idRule)
		return
	}
	it, err := s.store.Get(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("item %q not found", id))
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, it)
}

// POST /items -> 201 | 400 | 409 duplicate | 415 not JSON
func (s *Server) createItem(w http.ResponseWriter, r *http.Request) {
	in, ok := decodeItem(w, r)
	if !ok {
		return
	}
	if !validID.MatchString(in.ID) {
		writeError(w, http.StatusBadRequest, idRule)
		return
	}
	created, err := s.store.Create(r.Context(), in)
	if errors.Is(err, ErrAlreadyExists) {
		writeError(w, http.StatusConflict, fmt.Sprintf("item %q already exists", in.ID))
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	w.Header().Set("Location", "/items/"+created.ID)
	writeJSON(w, http.StatusCreated, created)
}

// PUT /items/{id} -> 200 | 400 | 404 | 415
func (s *Server) updateItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID.MatchString(id) {
		writeError(w, http.StatusBadRequest, idRule)
		return
	}
	in, ok := decodeItem(w, r)
	if !ok {
		return
	}
	if in.ID != "" && in.ID != id {
		writeError(w, http.StatusBadRequest, "id in body does not match id in URL")
		return
	}
	updated, err := s.store.Update(r.Context(), id, in)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("item %q not found", id))
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// DELETE /items/{id} -> 204 | 400 | 404
func (s *Server) deleteItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validID.MatchString(id) {
		writeError(w, http.StatusBadRequest, idRule)
		return
	}
	err := s.store.Delete(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("item %q not found", id))
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- helpers ----

// decodeItem accepts only a JSON body (Content-Type: application/json).
func decodeItem(w http.ResponseWriter, r *http.Request) (Item, bool) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
		return Item{}, false
	}
	var in Item
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return Item{}, false
	}
	if in.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return Item{}, false
	}
	if in.Price < 0 {
		writeError(w, http.StatusBadRequest, "price must be >= 0")
		return Item{}, false
	}
	return in, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func internalError(w http.ResponseWriter, err error) {
	log.Printf("internal error: %v", err)
	writeError(w, http.StatusInternalServerError, "internal server error")
}
