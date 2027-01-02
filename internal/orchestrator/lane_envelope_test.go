package orchestrator

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sydlexius/canticle/internal/circuit"
	"github.com/sydlexius/canticle/internal/models"
	"github.com/sydlexius/canticle/internal/musixmatch"
	"github.com/sydlexius/canticle/internal/providers"
)

type envelopeTransport struct {
	body  string
	calls int
}

func (e *envelopeTransport) RoundTrip(*http.Request) (*http.Response, error) {
	e.calls++
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(e.body))}, nil
}

// An HTTP 200 carrying a throttle or refusal envelope opens the real client's
// lane (#1811).
func TestMusixmatchEnvelopeTripsLaneBreaker(t *testing.T) {
	for _, tc := range []struct {
		code    string
		is      error
		outcome OutcomeClass
		refused bool
	}{
		{"429", musixmatch.ErrRateLimited, OutcomeAuthRateLimit, false},
		{"403", musixmatch.ErrForbidden, OutcomeTransport, true},
	} {
		t.Run(tc.code, func(t *testing.T) {
			tr := &envelopeTransport{body: `{"message":{"header":{"status_code":` + tc.code + `},"body":""}}`}
			client := musixmatch.NewClientWithHTTP("token", &http.Client{Transport: tr})
			cb := circuit.New(time.Minute, time.Hour)
			l := NewProviderLane(providers.New("musixmatch", client), cb)
			now := time.Now()
			cb.SetClock(func() time.Time { return now })
			o, err := New(ModeOrdered, l)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			track := models.Track{TrackName: "title", ArtistName: "artist"}

			_, err = l.FindLyrics(context.Background(), track, "")
			if !errors.Is(err, tc.is) || ClassifyOutcome(err) != tc.outcome {
				t.Fatalf("err = %v (outcome %v); want %v and %v", err, ClassifyOutcome(err), tc.is, tc.outcome)
			}
			if h := o.LaneHealth()[0]; h.State != LaneStateOpen || h.Refused != tc.refused {
				t.Fatalf("health = %+v; want open, Refused=%t", h, tc.refused)
			}
			if _, err := l.FindLyrics(context.Background(), track, ""); !errors.Is(err, ErrLaneUnavailable) || tr.calls != 1 {
				t.Fatalf("second call: err = %v, requests = %d; want ErrLaneUnavailable and 1", err, tr.calls)
			}
		})
	}
}
