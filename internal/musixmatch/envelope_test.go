package musixmatch

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/sydlexius/canticle/internal/failsig"
	"github.com/sydlexius/canticle/internal/models"
)

// goodMacro is a matcher and subtitle pair that resolves to a synced song.
const goodMacro = `"body":{"macro_calls":{` +
	`"matcher.track.get":{"message":{"header":{"status_code":200},"body":{"track":{"track_name":"title","artist_name":"artist","has_subtitles":1}}}},` +
	`"track.subtitles.get":{"message":{"body":{"subtitle_list":[{"subtitle":{"subtitle_body":"[{\"text\":\"line\",\"time\":{\"total\":1}}]"}}]}}}}}`

func lookup(t *testing.T, body string) (models.Song, error) {
	t.Helper()
	c := NewClient("fake-secret-token")
	c.httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, body), nil
	})}
	return c.FindLyrics(context.Background(), models.Track{TrackName: "title", ArtistName: "artist"})
}

// assertNoSecrets checks an error against every synthetic private value the
// fixtures plant.
func assertNoSecrets(t *testing.T, err error) {
	t.Helper()
	for _, secret := range []string{"fake-secret", "http://", "https://"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error %q carries %q", err, secret)
		}
	}
}

// A non-200 envelope is decided before any sub-call (#1811).
func TestFindLyricsEnvelopeStatus(t *testing.T) {
	cases := []struct {
		name   string
		header string
		is     []error
		want   string
		class  failsig.Class
	}{
		{"401 renew", `"status_code":401,"hint":"renew"`,
			[]error{ErrTokenRenewalRequired, ErrUnauthorized},
			"musixmatch: token renewal required: token renewal required", failsig.Transient},
		{"401 bare", `"status_code":401`, []error{ErrUnauthorized},
			"musixmatch: unauthorized: envelope status_code 401", failsig.Transient},
		{"401 unknown hint", `"status_code":401,"hint":"fake-secret-hint"`, []error{ErrUnauthorized},
			"musixmatch: unauthorized: envelope status_code 401", failsig.Transient},
		{"401 captcha", `"status_code":401,"hint":"captcha"`, []error{ErrUnauthorized},
			"musixmatch: unauthorized: envelope status_code 401 (hint=captcha)", failsig.Transient},
		{"429 renew must not mint", `"status_code":429,"hint":"renew"`, []error{ErrRateLimited},
			"musixmatch: rate limited: envelope status_code 429 (hint=renew)", failsig.Transient},
		{"403", `"status_code":403`, []error{ErrForbidden},
			"musixmatch API error: envelope status_code 403", failsig.Persistent},
		{"429", `"status_code":429`, []error{ErrRateLimited},
			"musixmatch: rate limited: envelope status_code 429", failsig.Transient},
		{"503", `"status_code":503`, nil, "musixmatch: envelope status_code 503", failsig.Transient},
		{"404", `"status_code":404`, nil, "musixmatch: envelope status_code 404", failsig.Persistent},
		{"literal 0", `"status_code":0`, nil, "musixmatch: envelope status_code 0", failsig.Persistent},
	}
	sentinels := []error{ErrTokenRenewalRequired, ErrUnauthorized, ErrForbidden, ErrRateLimited, ErrNotFound}
	for _, tc := range cases {
		// An empty body, and a good inner matcher the envelope must override.
		for _, rest := range []string{`"body":""`, goodMacro} {
			t.Run(tc.name, func(t *testing.T) {
				_, err := lookup(t, `{"message":{"header":{`+tc.header+`},`+rest+`}}`)
				if err == nil || err.Error() != tc.want {
					t.Fatalf("error = %v; want %q", err, tc.want)
				}
				for _, s := range sentinels {
					want := false
					for _, w := range tc.is {
						want = want || w == s
					}
					if errors.Is(err, s) != want {
						t.Errorf("errors.Is(%v, %v) = %t; want %t", err, s, !want, want)
					}
				}
				if IsBenignMiss(err) {
					t.Errorf("IsBenignMiss(%v) = true", err)
				}
				if got := failsig.Classify(failsig.Normalize(err.Error())); got != tc.class {
					t.Errorf("class = %s; want %s", got, tc.class)
				}
				assertNoSecrets(t, err)
			})
		}
	}
}

// An absent or unreadable envelope status must not fail a good lookup.
func TestFindLyricsUnusableEnvelopeStatusStillSucceeds(t *testing.T) {
	for name, header := range map[string]string{
		"ok":       `"header":{"status_code":200},`,
		"missing":  ``,
		"string":   `"header":{"status_code":"429"},`,
		"fraction": `"header":{"status_code":429.5},`,
		"null":     `"header":{"status_code":null},`,
	} {
		t.Run(name, func(t *testing.T) {
			song, err := lookup(t, `{"message":{`+header+goodMacro+`}}`)
			if err != nil || len(song.Subtitles.Lines) != 1 {
				t.Fatalf("lines = %d, err = %v; want 1 line and no error", len(song.Subtitles.Lines), err)
			}
		})
	}
}

// A response with no usable matcher status says so, with fixed words only.
func TestFindLyricsUnusableMatcherStatus(t *testing.T) {
	const ok = `"header":{"status_code":200},`
	status := func(raw string) string {
		return ok + `"body":{"macro_calls":{"matcher.track.get":{"message":{"header":{"status_code":` + raw +
			`},"body":{"track":{"track_name":"fake-secret-track"}}}}}}`
	}
	const invalid = "musixmatch: matcher status invalid (envelope=200, macro_calls=object, calls=matcher.track.get)"
	cases := []struct{ name, message, want string }{
		{"absent sub-call, keys out of order",
			ok + `"body":{"macro_calls":{"userblob.get":{},"fake-secret-key":{},"track.richsync.get":{},` +
				`"track.subtitles.get":{},"track.snippet.get":{},"track.lyrics.get":{},"fake-secret-key2":{}}}`,
			"musixmatch: matcher status missing (envelope=200, macro_calls=object, " +
				"calls=track.lyrics.get,track.snippet.get,track.subtitles.get,track.richsync.get,userblob.get,unknown)"},
		{"empty macro_calls", ok + `"body":{"macro_calls":{}}`,
			"musixmatch: matcher status missing (envelope=200, macro_calls=object, calls=none)"},
		{"absent macro_calls", ok + `"body":""`,
			"musixmatch: matcher status missing (envelope=200, macro_calls=missing, calls=none)"},
		{"non-object macro_calls", ok + `"body":{"macro_calls":["fake-secret-entry"]}`,
			"musixmatch: matcher status missing (envelope=200, macro_calls=non-object, calls=none)"},
		{"known hint", `"header":{"status_code":200,"hint":"captcha"},"body":""`,
			"musixmatch: matcher status missing (envelope=200, hint=captcha, macro_calls=missing, calls=none)"},
		{"unknown hint", `"header":{"status_code":200,"hint":"fake-secret-hint"},"body":""`,
			"musixmatch: matcher status missing (envelope=200, macro_calls=missing, calls=none)"},
		{"no envelope status", `"body":{}`,
			"musixmatch: matcher status missing (envelope=missing, macro_calls=missing, calls=none)"},
		{"invalid envelope status", `"header":{"status_code":"fake-secret-code"},"body":{}`,
			"musixmatch: matcher status missing (envelope=invalid, macro_calls=missing, calls=none)"},
		{"absent status", ok + `"body":{"macro_calls":{"matcher.track.get":{"message":{}}}}`,
			"musixmatch: matcher status missing (envelope=200, macro_calls=object, calls=matcher.track.get)"},
		{"string status", status(`"fake-secret-status"`), invalid},
		{"numeric string status", status(`"200"`), invalid},
		{"null status", status(`null`), invalid},
		{"fraction status", status(`200.5`), invalid},
		{"overflow status", status(`99999999999999999999`), invalid},
		{"literal 0", status(`0`), "musixmatch: unexpected matcher status_code 0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := lookup(t, `{"message":{`+tc.message+`}}`)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("error = %v; want %q", err, tc.want)
			}
			if IsBenignMiss(err) {
				t.Errorf("IsBenignMiss(%v) = true", err)
			}
			if got := failsig.Normalize(err.Error()); got != tc.want {
				t.Errorf("signature = %q; want the error unchanged", got)
			}
			assertNoSecrets(t, err)
		})
	}
}

// A body that is not JSON must not be quoted in the stored error.
func TestFindLyricsInvalidJSONIsNotQuoted(t *testing.T) {
	_, err := lookup(t, `{"message":{"body":fake-secret-lyric}}`)
	if err == nil || err.Error() != "musixmatch: response is not valid JSON" {
		t.Fatalf("error = %v; want the fixed text", err)
	}
	if IsBenignMiss(err) {
		t.Errorf("IsBenignMiss(%v) = true", err)
	}
}

func TestMintTokenInvalidJSONIsNotQuoted(t *testing.T) {
	m := NewTokenMinter(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusOK, `{"message":{"body":{"user_token":fake-secret-token}}}`), nil
	})})
	_, err := m.Mint(context.Background())
	if err == nil || err.Error() != "musixmatch: token response is not valid JSON" {
		t.Fatalf("error = %v; want the fixed text", err)
	}
}
