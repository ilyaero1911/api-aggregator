package adapters

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestToolHTTPDoesNotFollowCredentialRedirect(t *testing.T) {
	var leaked atomic.Bool
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked.Store(true); w.WriteHeader(200) }))
	defer destination.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, destination.URL, http.StatusFound) }))
	defer redirect.Close()
	client := ChatHTTP{Provider: "anthropic", BaseURL: redirect.URL, APIKey: "fixture-key", Client: redirect.Client()}
	if _, err := client.Call(context.Background(), toolRequest(), nil); err == nil || leaked.Load() {
		t.Fatal("редирект с ключом не должен выполняться", err, leaked.Load())
	}
}
