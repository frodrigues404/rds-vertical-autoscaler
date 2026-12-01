package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func post(t *testing.T, f Format) map[string]any {
	t.Helper()
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type = %q", r.Header.Get("Content-Type"))
		}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()

	err := New(srv.URL, f).Notify(context.Background(), Message{
		Level: LevelSuccess, Title: "Scale up concluído", Summary: "db1",
		Facts: []Fact{{Title: "De", Value: "db.t3.micro"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func checkCard(t *testing.T, card map[string]any) {
	t.Helper()
	if card["type"] != "AdaptiveCard" || card["version"] != "1.4" {
		t.Fatalf("card = %v", card)
	}
	body := card["body"].([]any)
	if len(body) != 3 || body[0].(map[string]any)["color"] != "Good" {
		t.Fatalf("body = %v", body)
	}
}

func TestNotifyPostsTheCard(t *testing.T) {
	checkCard(t, post(t, FormatCard))
}

func TestNotifyPostsAMessage(t *testing.T) {
	got := post(t, FormatMessage)
	att := got["attachments"].([]any)[0].(map[string]any)
	if got["type"] != "message" || att["contentType"] != "application/vnd.microsoft.card.adaptive" {
		t.Fatalf("payload = %v", got)
	}
	checkCard(t, att["content"].(map[string]any))
}

func TestParseFormat(t *testing.T) {
	for in, want := range map[string]Format{"": FormatCard, "card": FormatCard, "message": FormatMessage} {
		if got, err := ParseFormat(in); err != nil || got != want {
			t.Errorf("ParseFormat(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := ParseFormat("teams"); err == nil {
		t.Error("expected an error for an unknown format")
	}
}

func TestNotifyReportsHTTPErrorsWithoutTheURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "flow disabled", http.StatusBadRequest)
	}))
	defer srv.Close()
	err := New(srv.URL+"/secret-sig", FormatCard).Notify(context.Background(), Message{Title: "x"})
	if err == nil || !strings.Contains(err.Error(), "400") || strings.Contains(err.Error(), "secret-sig") {
		t.Fatalf("err = %v", err)
	}

	srv.Close()
	err = New(srv.URL+"/secret-sig", FormatCard).Notify(context.Background(), Message{Title: "x"})
	if err == nil || strings.Contains(err.Error(), "secret-sig") {
		t.Fatalf("err = %v", err)
	}
}

func TestEmptyURLDisables(t *testing.T) {
	if New("", FormatCard) != nil {
		t.Fatal("expected nil notifier")
	}
}
