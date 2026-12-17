package providers

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/LowGok/my-chef/internal/domain"
)

func TestPlannerDispatchRequiresCurrentPermissionForEveryStage(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewRGBA(image.Rect(0, 0, 1, 1))); err != nil {
		t.Fatal(err)
	}
	validImage := `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"` +
		base64.StdEncoding.EncodeToString(encoded.Bytes()) + `"}}]}}]}`
	var calls []string
	var blocked bool
	remote, err := NewRemote(Credentials{
		APIKey: "fixture", RecipeModel: "recipes", ImageModel: "images",
		CloudName: "fixture", CloudKey: "fixture", CloudSecret: "fixture",
	}, RemoteOptions{
		RequirePlannerDispatch: true,
		Endpoint:               "https://provider.fixture.invalid",
		CloudinaryEndpoint:     "https://images.fixture.invalid/upload",
		Client: &http.Client{Transport: plannerPayloadTransport(func(req *http.Request) (*http.Response, error) {
			switch {
			case strings.HasSuffix(req.URL.Path, "/images:generateContent"):
				calls = append(calls, "image")
				blocked = true
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(validImage))}, nil
			case req.URL.Path == "/upload":
				calls = append(calls, "upload")
			default:
				calls = append(calls, "text")
			}
			return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := providerRequest()
	_, _ = remote.Generate(t.Context(), request)
	if len(calls) != 0 {
		t.Fatalf("generation without permission reached the provider: %v", calls)
	}
	var stages []PlannerDispatchStage
	permitted := WithPlannerDispatch(t.Context(), func(stage PlannerDispatchStage) error {
		stages = append(stages, stage)
		if blocked {
			return errors.New("permission closed")
		}
		return nil
	})
	_, _ = remote.Generate(permitted, request)
	blocked = true
	_, _ = remote.Generate(permitted, request)
	if len(calls) != 1 || calls[0] != "text" || len(stages) != 2 || stages[1] != PlannerTextDispatch {
		t.Fatalf("text retry crossed the closed gate: calls=%v, permissions=%v", calls, stages)
	}
	blocked = false
	recipe := domain.RecipeContent{Title: "Fixture soup"}
	_, _ = remote.Image(permitted, recipe)
	if len(calls) != 2 || calls[1] != "image" || len(stages) != 4 ||
		stages[2] != PlannerImageDispatch || stages[3] != PlannerUploadDispatch {
		t.Fatalf("upload after image crossed the closed gate: calls=%v, permissions=%v", calls, stages)
	}

	cancelled, cancel := context.WithCancel(permitted)
	cancel()
	blocked = false
	_, _ = remote.Generate(cancelled, request)
	if len(calls) != 2 {
		t.Fatalf("cancelled context reached the provider: %v", calls)
	}
}
