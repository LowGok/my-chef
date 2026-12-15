package providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LowGok/my-chef/internal/domain"
)

func TestImageGenerationUploadsWithServerSideCredentials(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	var imageCalls, uploads atomic.Int32
	cloud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uploads.Add(1)
		user, password, ok := r.BasicAuth()
		if !ok || user != "cloud-key" || password != "cloud-secret" {
			t.Error("upload authentication missing")
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		defer func() { _ = file.Close() }()
		data, err := io.ReadAll(file)
		if err != nil || !bytes.Equal(data, encoded.Bytes()) {
			t.Error("uploaded image changed")
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"secure_url": "https://res.cloudinary.com/test/meal.png", "public_id": "mychef/meal"})
	}))
	defer cloud.Close()
	gemini := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		imageCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"inlineData": map[string]string{"mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(encoded.Bytes())}}}}}}})
	}))
	defer gemini.Close()
	p, err := NewRemote(Credentials{APIKey: "gemini-key", RecipeModel: "recipes", ImageModel: "images", CloudName: "test", CloudKey: "cloud-key", CloudSecret: "cloud-secret"}, RemoteOptions{Endpoint: gemini.URL, CloudinaryEndpoint: cloud.URL})
	if err != nil {
		t.Fatal(err)
	}
	result, err := p.Image(context.Background(), domain.RecipeContent{Title: "Dinner"})
	if err != nil || result.PublicID != "mychef/meal" || imageCalls.Load() != 1 || uploads.Load() != 1 {
		t.Fatalf("image flow: %+v %v %d %d", result, err, imageCalls.Load(), uploads.Load())
	}
}

func providerRequest() domain.GenerationRequest {
	return domain.GenerationRequest{MenuInput: domain.MenuInput{Dates: []string{"2026-12-31"}, Adults: 2, MaxMinutes: 30, Budget: "low", Region: "Belgium", Creativity: 5}, Preferences: domain.EmptyPreferences(), CurrentDate: "2026-10-27", OperationID: "1"}
}
func TestStructuredGenerationAndPrivateTrace(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("x-goog-api-key") != "test-secret-value" {
			t.Error("missing key header")
		}
		if strings.Contains(r.URL.RawQuery, "test-secret-value") {
			t.Error("key leaked into URL")
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("invalid request")
		}
		config, ok := body["generationConfig"].(map[string]any)
		if !ok || config["responseJsonSchema"] == nil {
			t.Error("missing schema")
		}
		recipes, _ := (Fixture{}).Generate(r.Context(), providerRequest())
		content, _ := json.Marshal(map[string]any{"recipes": recipes})
		_ = json.NewEncoder(w).Encode(map[string]any{"candidates": []any{map[string]any{"finishReason": "STOP", "content": map[string]any{"parts": []any{map[string]any{"text": string(content)}}}}}})
	}))
	defer server.Close()
	root := filepath.Join(t.TempDir(), "traces")
	p, err := NewRemote(Credentials{APIKey: "test-secret-value", RecipeModel: "test-model", ImageModel: "test-image"}, RemoteOptions{Endpoint: server.URL, TraceDir: root})
	if err != nil {
		t.Fatal(err)
	}
	recipes, err := p.Generate(context.Background(), providerRequest())
	if err != nil || len(recipes) != 1 || calls.Load() != 1 {
		t.Fatalf("generate: %v %d", err, calls.Load())
	}
	if string(*recipes[0].Ingredients[0].Quantity) != "0.12345678901234567890123456789" {
		t.Fatal("quantity precision lost")
	}
	if err = filepath.Walk(root, func(path string, info os.FileInfo, e error) error {
		if e != nil {
			return e
		}
		if info.IsDir() {
			if info.Mode().Perm() != 0o700 {
				t.Errorf("directory permissions: %v", info.Mode())
			}
			return nil
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("file permissions: %v", info.Mode())
		}
		data, e := os.ReadFile(path)
		if e != nil {
			return e
		}
		if strings.Contains(string(data), "test-secret-value") {
			t.Error("trace leaked key")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
func TestQuotaAndRedirectAreNotRetried(t *testing.T) {
	for _, status := range []int{429, 302} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			var redirected atomic.Int32
			target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				redirected.Add(1)
				_, _ = io.WriteString(w, "unexpected")
			}))
			defer target.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Location", target.URL)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "provider failure containing test-secret-value")
			}))
			defer server.Close()
			p, err := NewRemote(Credentials{APIKey: "test-secret-value", RecipeModel: "test", ImageModel: "image"}, RemoteOptions{Endpoint: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = p.Generate(context.Background(), providerRequest()); err == nil {
				t.Fatal("provider failure accepted")
			}
			if calls.Load() != 1 || redirected.Load() != 0 {
				t.Fatalf("calls %d redirects %d", calls.Load(), redirected.Load())
			}
			if strings.Contains(err.Error(), "test-secret-value") {
				t.Fatal("public error leaked key")
			}
		})
	}
}

type plannerPayloadTransport func(*http.Request) (*http.Response, error)

func (f plannerPayloadTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestPlannerProviderPayloadText(t *testing.T) {
	input := providerRequest()
	input.OperationID = "8497123"
	input.ReplaceExisting = true
	input.FavoriteRevisions = map[string]string{"2026-12-31": "private-revision"}
	input.Favorites = []domain.PlannedFavorite{{Date: "2026-12-31", Recipe: domain.Recipe{Title: "local favorite"}}}
	input.Preferences.Allergens = []string{"sesame"}
	input.Preferences.Diet = []string{"vegetarian"}
	want := `{"dates":["2026-12-31"],"adults":2,"children":0,"maxMinutes":30,"budget":"low","region":"Belgium","creativity":5,"preferences":{"diet":["vegetarian"],"allergens":["sesame"],"dislikes":[],"technique":[],"effort":"Quick weekday meals"},"currentDate":"2026-10-27"}`
	traceRoot := t.TempDir()
	calls := 0
	remote, err := NewRemote(Credentials{APIKey: "fixture", RecipeModel: "recipes", ImageModel: "images"}, RemoteOptions{
		Endpoint: "https://provider.fixture.invalid",
		TraceDir: traceRoot,
		Client: &http.Client{Transport: plannerPayloadTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			prompt := plannerPromptWithoutStorage(t, r)
			var got, expected any
			if err := json.Unmarshal([]byte(prompt), &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(want), &expected); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, expected) {
				t.Error("Gemini text prompt differs from the planner field allowlist")
			}
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := remote.Generate(t.Context(), input); err == nil || calls != 1 {
		t.Fatalf("intercepted generation returned %v after %d calls", err, calls)
	}
	traces, err := os.ReadDir(traceRoot)
	if err != nil || len(traces) != 1 || !strings.HasPrefix(traces[0].Name(), "generation-"+input.OperationID+"-") {
		t.Fatal("local operation identity was not retained for trace cleanup")
	}
}

func TestPlannerProviderPayloadImage(t *testing.T) {
	calls := 0
	remote, err := NewRemote(Credentials{
		APIKey: "fixture", RecipeModel: "recipes", ImageModel: "images",
		CloudName: "fixture", CloudKey: "fixture", CloudSecret: "fixture",
	}, RemoteOptions{
		Endpoint: "https://provider.fixture.invalid",
		Client: &http.Client{Transport: plannerPayloadTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if got := plannerPromptWithoutStorage(t, r); got != "Create one realistic food photograph of a plated serving of Soup. Ingredients: carrot, Natural light, no text or lettering." {
				t.Error("Gemini image prompt differs from the recipe field allowlist")
			}
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	recipe := domain.RecipeContent{Title: "Soup", Ingredients: []domain.IngredientContent{{Name: "carrot"}}, AllergenNote: "private proof"}
	if _, err := remote.Image(t.Context(), recipe); err == nil || calls != 1 {
		t.Fatalf("intercepted image returned %v after %d calls", err, calls)
	}
}

func plannerPromptWithoutStorage(t *testing.T, r *http.Request) string {
	t.Helper()
	var body struct {
		Store    *bool `json:"store"`
		Contents []struct {
			Parts []struct {
				Text string `json:"text"`
			} `json:"parts"`
		} `json:"contents"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Store == nil || *body.Store || len(body.Contents) != 1 || len(body.Contents[0].Parts) != 1 {
		t.Fatal("Gemini request must have one prompt and explicit store:false")
	}
	return body.Contents[0].Parts[0].Text
}
