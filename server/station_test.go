package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testStation(t *testing.T) *Station {
	t.Helper()
	s, err := openStation(filepath.Join(t.TempDir(), "station.db"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.db.Close() })
	for _, kind := range []string{"one", "tug", "contest", "scale", "stars", "heat"} {
		p := preset(kind)
		p.ID = kind
		b, _ := json.Marshal(p)
		if _, err := s.db.Exec("INSERT INTO polls(id,status,state) VALUES(?,'live',?)", kind, b); err != nil {
			t.Fatal(err)
		}
	}
	return s
}
func testGuest(t *testing.T, s *Station) Session {
	t.Helper()
	v, err := s.newSession()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestDurableClicksIdentityAndRetry(t *testing.T) {
	s := testStation(t)
	v := testGuest(t, s)
	now := time.Now().UnixMilli()
	if err := s.click("one", v, 1, "first-request", now); err != nil {
		t.Fatal(err)
	}
	if err := s.click("one", v, 1, "first-request", now); err != nil {
		t.Fatal("idempotent retry", err)
	}
	if err := s.click("one", v, 0, "another-request", now); !errors.Is(err, errVoted) {
		t.Fatal("second ballot", err)
	}
	if err := s.click("one", testGuest(t, s), 0, "other-browser", now); err != nil {
		t.Fatal(err)
	}
	p, _ := s.poll("one")
	if p.Total() != 2 || p.Counts[1] != 1 {
		t.Fatal(p)
	}
	if err := s.click("tug", v, 99, "bad-choice", now); err == nil {
		t.Fatal("invalid choice accepted")
	}
	for i := 0; i < 7; i++ {
		if err := s.click("tug", v, 0, fmt.Sprint(i), now); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.click("tug", v, 0, "too-fast", now); !errors.Is(err, errCooldown) {
		t.Fatal("rate limit", err)
	}
	if err := s.click("tug", v, 0, "after-rest", now+1000); err != nil {
		t.Fatal(err)
	}
}

func TestScaleOneVotePerBrowserAndLiveControls(t *testing.T) {
	s := testStation(t)
	first, second := testGuest(t, s), testGuest(t, s)
	now := time.Now().UnixMilli()
	handler := s.routes()
	get := func(path string, session Session) string {
		t.Helper()
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, requestWithSession("GET", path, "", session))
		if rr.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
		return rr.Body.String()
	}
	if body := get("/poll/scale", first); !strings.Contains(body, `action="/poll/scale/click/9"`) {
		t.Fatal("rating controls missing")
	}
	if err := s.click("scale", first, 9, "first-rating", now); err != nil {
		t.Fatal(err)
	}
	if err := s.click("scale", first, 9, "first-rating", now); err != nil {
		t.Fatal("retry failed", err)
	}
	if err := s.click("scale", first, 0, "another-rating", now); !errors.Is(err, errVoted) {
		t.Fatal("second rating accepted", err)
	}
	if err := s.click("scale", second, 0, "other-browser", now); err != nil {
		t.Fatal(err)
	}
	p, err := s.poll("scale")
	if err != nil || p.Total() != 2 || p.Average() != "5.5" {
		t.Fatal(p, err)
	}
	for _, path := range []string{"/poll/scale", "/live?poll=scale"} {
		body := get(path, first)
		if strings.Contains(body, `action="/poll/scale/click/`) || !strings.Contains(body, "Your vote is recorded") {
			t.Fatalf("%s still offers a vote or lacks receipt", path)
		}
	}
}

func TestExistingScaleVotesBecomeBallots(t *testing.T) {
	s := testStation(t)
	v := testGuest(t, s)
	now := time.Now().UnixMilli()
	if err := s.click("scale", v, 4, "old-rating", now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("DELETE FROM ballots WHERE poll='scale'"); err != nil {
		t.Fatal(err)
	}
	if err := s.initializeEvents(now); err != nil {
		t.Fatal(err)
	}
	if err := s.initializeEvents(now); err != nil {
		t.Fatal("migration is not repeatable", err)
	}
	if err := s.click("scale", v, 3, "new-rating", now); !errors.Is(err, errVoted) {
		t.Fatal("previous rater could vote again", err)
	}
	p, _ := s.poll("scale")
	if p.Total() != 1 {
		t.Fatal(p)
	}
}

func TestStarControlsAndRetiredPulse(t *testing.T) {
	s := testStation(t)
	v := testGuest(t, s)
	rr := httptest.NewRecorder()
	s.routes().ServeHTTP(rr, requestWithSession("GET", "/poll/stars", "", v))
	body := rr.Body.String()
	if rr.Code != http.StatusOK || strings.Count(body, `<svg aria-hidden="true" viewBox="0 0 24 24">`) != 5 || !strings.Contains(body, `aria-label="5 stars"`) {
		t.Fatal("star controls missing", rr.Code, body)
	}
	now := time.Now().UnixMilli()
	if err := s.click("stars", v, 4, "star-rating-1", now); err != nil {
		t.Fatal(err)
	}
	if err := s.click("stars", v, 0, "star-rating-2", now); err != nil {
		t.Fatal("star ratings should still be repeatable", err)
	}
	p := newEvent("pulse", "A legacy pulse event", []string{"Spark"}, now)
	board, err := s.board(v)
	if err != nil {
		t.Fatal(err)
	}
	p.ID, p.Scope, p.Ends = "legacy-pulse", "community", board.Poll.Ends+eventWeek
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO polls(id,status,state) VALUES(?,'live',?)", p.ID, raw); err != nil {
		t.Fatal(err)
	}
	if err := s.click(p.ID, v, 0, "retired-pulse", now); err == nil {
		t.Fatal("retired pulse accepted a click")
	}
	rr = httptest.NewRecorder()
	s.routes().ServeHTTP(rr, requestWithSession("GET", "/poll/"+p.ID, "", v))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "format has been retired") || strings.Contains(rr.Body.String(), `action="/poll/legacy-pulse/click/`) {
		t.Fatal("retired pulse controls visible", rr.Code, rr.Body.String())
	}
	admin := testAccount(t, s, "pulse-moderator")
	if _, err := s.db.Exec("UPDATE accounts SET role='admin' WHERE id=?", admin.AccountID); err != nil {
		t.Fatal(err)
	}
	if err := s.moderate(admin, "nominate", p.ID, now); err == nil {
		t.Fatal("retired pulse was nominated")
	}
}

func TestFrozenExport(t *testing.T) {
	s := testStation(t)
	v := testGuest(t, s)
	now := time.Now().UnixMilli()
	if err := s.click("contest", v, 0, "click-one", now); err != nil {
		t.Fatal(err)
	}
	if err := s.click("contest", v, 0, "click-two", now+30000); err != nil {
		t.Fatal(err)
	}
	if err := s.archive("contest", now+60000); err != nil {
		t.Fatal(err)
	}
	p, _ := s.poll("contest")
	if p.Total() != 2 {
		t.Fatal(p)
	}
	var before, after []byte
	var digest string
	if err := s.db.QueryRow("SELECT payload,sha256 FROM archives WHERE poll='contest'").Scan(&before, &digest); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(before)
	if hex.EncodeToString(hash[:]) != digest {
		t.Fatal("checksum")
	}
	var a Archive
	if err := json.Unmarshal(before, &a); err != nil {
		t.Fatal(err)
	}
	if len(a.History) != 2 || a.Poll.Status != "archived" {
		t.Fatal(a)
	}
	if err := s.archive("contest", now+120000); err != nil {
		t.Fatal(err)
	}
	s.db.QueryRow("SELECT payload FROM archives WHERE poll='contest'").Scan(&after)
	if !bytes.Equal(before, after) {
		t.Fatal("repeat archive changed export")
	}
	if err := s.click("contest", v, 0, "late-click", now+120000); !errors.Is(err, errClosed) {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE archives SET payload='oops' WHERE poll='contest'"); err == nil {
		t.Fatal("archive mutated")
	}
	id, err := s.rematch("contest")
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.rematch("contest")
	if err != nil || id != again {
		t.Fatal("rematch retry", err)
	}
	next, _ := s.poll(id)
	if next.Parent != "contest" || next.Total() != 0 || next.Status != "live" {
		t.Fatal(next)
	}
}

func TestClosureRacesPreserveExactlyAcceptedClicks(t *testing.T) {
	s := testStation(t)
	var accepted atomic.Int64
	var wg sync.WaitGroup
	guests := make([]Session, 30)
	for i := range guests {
		guests[i] = testGuest(t, s)
	}
	start := make(chan struct{})
	for i, v := range guests {
		wg.Add(1)
		go func(i int, v Session) {
			defer wg.Done()
			<-start
			err := s.click("contest", v, i%2, fmt.Sprint(i), time.Now().UnixMilli())
			if err == nil {
				accepted.Add(1)
			} else if !errors.Is(err, errClosed) {
				t.Error(err)
			}
		}(i, v)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if err := s.archive("contest", time.Now().UnixMilli()); err != nil {
			t.Error(err)
		}
	}()
	close(start)
	wg.Wait()
	p, _ := s.poll("contest")
	if p.Status != "archived" || p.Total() != accepted.Load() {
		t.Fatalf("%+v accepted %d", p, accepted.Load())
	}
	var raw []byte
	s.db.QueryRow("SELECT payload FROM archives WHERE poll='contest'").Scan(&raw)
	var a Archive
	json.Unmarshal(raw, &a)
	if a.Poll.Total() != accepted.Load() || int64(len(a.History)) != accepted.Load() {
		t.Fatal("inconsistent archive")
	}
}

func TestRestartKeepsResultsAndArchives(t *testing.T) {
	path := filepath.Join(t.TempDir(), "station.db")
	s, err := openStation(path, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	p0 := preset("stars")
	p0.ID = "stars"
	b0, _ := json.Marshal(p0)
	if _, err = s.db.Exec("INSERT INTO polls(id,status,state) VALUES('stars','live',?)", b0); err != nil {
		t.Fatal(err)
	}
	v := testGuest(t, s)
	if err = s.click("stars", v, 4, "five-stars", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err = s.archive("stars", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	s.db.Close()
	s, err = openStation(path, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	p, err := s.poll("stars")
	if err != nil || p.Status != "archived" || p.Average() != "5.0" {
		t.Fatal(p, err)
	}
	if _, err = s.session(v.ID); err != nil {
		t.Fatal("session lost", err)
	}
}

func TestPagesRenderAndRetiredEndpointsRejectWrites(t *testing.T) {
	s := testStation(t)
	handler := s.routes()
	for _, path := range []string{"/", "/archive", "/studio", "/poll/tug", "/poll/stars", "/poll/heat", "/poll/scale", "/poll/one", "/poll/contest"} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), "</html>") {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "ZgotmplZ") {
			t.Fatalf("unsafe template URL: %s", path)
		}
	}
	rr := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "http://example.com/click/A", nil)
	r.Header.Set("Origin", "http://example.com")
	handler.ServeHTTP(rr, r)
	if rr.Code != 410 {
		t.Fatal(rr.Code)
	}
	rr = httptest.NewRecorder()
	r = httptest.NewRequest("POST", "http://example.com/studio/tug/archive", nil)
	r.Header.Set("Origin", "https://evil.example")
	handler.ServeHTTP(rr, r)
	if rr.Code != http.StatusForbidden {
		t.Fatal("cross origin accepted")
	}
}

func TestArchivePageHasNoLiveSubscription(t *testing.T) {
	s := testStation(t)
	if err := s.archive("heat", time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	s.routes().ServeHTTP(rr, httptest.NewRequest("GET", "/archive/heat", nil))
	if rr.Code != 200 || strings.Contains(rr.Body.String(), "data-on-load") || strings.Contains(rr.Body.String(), "data-on-click") {
		t.Fatal(rr.Body.String())
	}
}

func TestArchiveIndexOmitsRoundsWithoutInteractions(t *testing.T) {
	s := testStation(t)
	now := time.Now().UnixMilli()
	for _, fixture := range []struct {
		id, kind, scope string
		active          bool
	}{
		{"empty-ballot", "one", "selection", false},
		{"empty-event", "tug", "community", false},
		{"voted-ballot", "one", "selection", true},
		{"played-event", "tug", "community", true},
	} {
		p := preset(fixture.kind)
		p.ID, p.Scope = fixture.id, fixture.scope
		if fixture.scope == "selection" {
			for _, title := range p.Options {
				candidate := preset("tug")
				candidate.Title = title
				p.Candidates = append(p.Candidates, candidate)
			}
		}
		if fixture.active {
			p.Counts[0] = 1
		}
		state, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("INSERT INTO polls(id,status,state) VALUES(?,'live',?)", p.ID, state); err != nil {
			t.Fatal(err)
		}
		if err := s.archive(p.ID, now); err != nil {
			t.Fatal(err)
		}
	}
	handler := s.routes()
	get := func(path string) string {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("%s: got HTTP %d", path, response.Code)
		}
		return response.Body.String()
	}
	index := get("/archive")
	for _, id := range []string{"empty-ballot", "empty-event"} {
		if strings.Contains(index, `href="/archive/`+id+`"`) {
			t.Errorf("archive index listed %s", id)
		}
		get("/archive/" + id)
		get("/archive/" + id + "/export")
	}
	for _, id := range []string{"voted-ballot", "played-event"} {
		if !strings.Contains(index, `href="/archive/`+id+`"`) {
			t.Errorf("archive index omitted %s", id)
		}
	}
}
