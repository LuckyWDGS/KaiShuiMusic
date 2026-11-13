package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/music"
)

func TestStreamTemporaryValidationFailureIsNotMissingAudio(t *testing.T) {
	server := &Server{music: music.NewService("")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	request := httptest.NewRequest(http.MethodGet, "/api/stream?source=fixture&id=retry&duration=180", nil).WithContext(ctx)
	response := httptest.NewRecorder()
	server.handleStream(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("temporary verification error must be retryable: status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestPlaybackResponseDistinguishesTemporaryFailure(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		status    int
		retryable bool
	}{
		{"timed out request", context.DeadlineExceeded, http.StatusServiceUnavailable, true},
		{"canceled request", context.Canceled, http.StatusServiceUnavailable, true},
		{"no complete source", errors.New("暂未找到可播放的完整音源"), http.StatusBadGateway, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			respondPlayback(recorder, nil, tc.err)
			var body struct {
				Error     string `json:"error"`
				Retryable bool   `json:"retryable"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != tc.status || body.Retryable != tc.retryable || body.Error == "" {
				t.Fatalf("status=%d, response=%s", recorder.Code, recorder.Body.String())
			}
		})
	}
}
