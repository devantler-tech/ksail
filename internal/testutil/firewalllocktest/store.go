// Package firewalllocktest models the provider-side atomic name reservation for tests.
package firewalllocktest

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/hetznercloud/hcloud-go/v2/hcloud/schema"
)

const (
	namePrefix = "ksail-firewall-lock-"
	firstID    = 1000000
)

type firewall struct {
	ID     int64             `json:"id"`
	Name   string            `json:"name"`
	Labels map[string]string `json:"labels"`
}

// Store tracks coordination firewalls at one mock provider endpoint.
type Store struct {
	mu    sync.Mutex
	byID  map[int64]firewall
	count int64
}

// Active counts the mock provider's outstanding reservations.
func (s *Store) Active() int {
	s.mu.Lock()
	defer s.mu.Unlock()

	return len(s.byID)
}

// ActiveWithLabel counts the outstanding reservations that a cleanup by this label would find.
func (s *Store) ActiveWithLabel(key, value string) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	count := 0

	for _, item := range s.byID {
		if item.Labels[key] == value {
			count++
		}
	}

	return count
}

// Wrap serves coordination objects and delegates ordinary fixture requests.
func (s *Store) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		name := request.URL.Query().Get("name")
		if request.Method == http.MethodGet && request.URL.Path == "/firewalls" &&
			strings.HasPrefix(name, namePrefix) {
			s.list(writer, name)

			return
		}

		if request.Method == http.MethodPost && request.URL.Path == "/firewalls" &&
			s.create(writer, request) {
			return
		}

		if id, ok := strings.CutPrefix(request.URL.Path, "/firewalls/"); ok {
			value, err := strconv.ParseInt(id, 10, 64)
			if err == nil && value >= firstID {
				s.byIdentifier(writer, request.Method, value)

				return
			}
		}

		next.ServeHTTP(writer, request)
	})
}

func (s *Store) list(writer http.ResponseWriter, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	results := []firewall{}

	for _, item := range s.byID {
		if item.Name == name {
			results = append(results, item)
		}
	}

	respond(writer, http.StatusOK, map[string]any{"firewalls": results})
}

func (s *Store) create(writer http.ResponseWriter, request *http.Request) bool {
	data, err := io.ReadAll(request.Body)
	if err != nil {
		http.Error(writer, "read firewall create", http.StatusBadRequest)

		return true
	}

	_ = request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(data))

	var input schema.FirewallCreateRequest

	err = json.Unmarshal(data, &input)
	if err != nil || !strings.HasPrefix(input.Name, namePrefix) {
		return false
	}

	if len(input.Rules) != 0 || len(input.ApplyTo) != 0 {
		http.Error(
			writer,
			"coordination object must be empty and unattached",
			http.StatusBadRequest,
		)

		return true
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, item := range s.byID {
		if item.Name == input.Name {
			respond(writer, http.StatusConflict, map[string]any{
				"error": map[string]string{
					"code":    "uniqueness_error",
					"message": "name is already used",
				},
			})

			return true
		}
	}

	if s.byID == nil {
		s.byID = make(map[int64]firewall)
	}

	resource := firewall{ID: firstID + s.count, Name: input.Name}
	if input.Labels != nil {
		resource.Labels = *input.Labels
	}

	s.count++
	s.byID[resource.ID] = resource

	respond(writer, http.StatusCreated, map[string]any{"firewall": resource, "actions": []any{}})

	return true
}

func (s *Store) byIdentifier(writer http.ResponseWriter, method string, resourceID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	item, exists := s.byID[resourceID]
	if !exists {
		respond(writer, http.StatusNotFound, map[string]any{
			"error": map[string]string{"code": "not_found", "message": "no such firewall"},
		})

		return
	}

	switch method {
	case http.MethodGet:
		respond(writer, http.StatusOK, map[string]any{"firewall": item})
	case http.MethodDelete:
		delete(s.byID, resourceID)
		writer.WriteHeader(http.StatusNoContent)
	default:
		http.Error(writer, "unexpected coordination request", http.StatusMethodNotAllowed)
	}
}

func respond(writer http.ResponseWriter, status int, body any) {
	data, err := json.Marshal(body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)

		return
	}

	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)

	_, _ = writer.Write(data)
}
