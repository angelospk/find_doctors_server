package ministry

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClient_CatalogCacheAndCopy(t *testing.T) {
	var unitCalls, docCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/p-appointment/api/v1/rv/searchhunits":
			unitCalls.Add(1)
			id := 1
			pref := 5
			_ = json.NewEncoder(w).Encode([]HUnit{{HUnit: &id, Prefecture: &pref, Name: "Hospital"}})
		case "/p-appointment/api/v1/rv/searchdoctors":
			docCalls.Add(1)
			sid := 9
			phone := "2100000000"
			_ = json.NewEncoder(w).Encode([]Doctor{{FirstName: "A", LastName: "B", Amka: "123", SpecialtyID: &sid, Phone: &phone}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	pref := 5
	up1 := SearchPayload{ForeasID: 1, SpecialityID: 9, PrefectureID: &pref, StartDate: "2026-12-23T10:00:00.000Z", EndDate: "2027-06-23T10:00:00.000Z"}
	up2 := SearchPayload{ForeasID: 1, SpecialityID: 9, PrefectureID: &pref, StartDate: "2026-12-23T12:15:00.000Z", EndDate: "2027-06-23T12:15:00.000Z"}

	u1, err := c.SearchHUnits(context.Background(), up1)
	if err != nil || len(u1) != 1 {
		t.Fatalf("SearchHUnits 1: %v %+v", err, u1)
	}
	u1[0].Name = "MUTATED"
	*u1[0].HUnit = 999
	*u1[0].Prefecture = 99
	u2, err := c.SearchHUnits(context.Background(), up2)
	if err != nil || len(u2) != 1 || u2[0].Name != "Hospital" || *u2[0].HUnit != 1 || *u2[0].Prefecture != 5 {
		t.Fatalf("SearchHUnits 2 cache/copy broken: %v %+v", err, u2)
	}
	if unitCalls.Load() != 1 {
		t.Fatalf("unitCalls = %d, want 1", unitCalls.Load())
	}

	dp1 := SearchDoctorsPayload{ForeasID: 19, SpecialityID: 9, PrefectureID: &pref, StartDate: "2026-12-23T10:00:00.000Z", EndDate: "2027-06-23T10:00:00.000Z"}
	dp2 := SearchDoctorsPayload{ForeasID: 19, SpecialityID: 9, PrefectureID: &pref, StartDate: "2026-12-23T11:30:00.000Z", EndDate: "2027-06-23T11:30:00.000Z"}
	d1, err := c.SearchDoctors(context.Background(), dp1)
	if err != nil || len(d1) != 1 {
		t.Fatalf("SearchDoctors 1: %v %+v", err, d1)
	}
	d1[0].FirstName = "MUTATED"
	*d1[0].SpecialtyID = 99
	*d1[0].Phone = "MUTATED"
	d2, err := c.SearchDoctors(context.Background(), dp2)
	if err != nil || len(d2) != 1 || d2[0].FirstName != "A" || *d2[0].SpecialtyID != 9 || *d2[0].Phone != "2100000000" {
		t.Fatalf("SearchDoctors 2 cache/copy broken: %v %+v", err, d2)
	}
	if docCalls.Load() != 1 {
		t.Fatalf("docCalls = %d, want 1", docCalls.Load())
	}
}

func TestClient_FirstAvailableSlotSingleflightIndependentCancel(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`"2026-12-29"`))
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	h := 42
	p := SearchPayload{HUnit: &h, ForeasID: 1, SpecialityID: 9, StartDate: "2026-12-23T10:00:00.000Z", EndDate: "2027-06-23T10:00:00.000Z"}

	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	err1Ch := make(chan error, 1)
	res2Ch := make(chan string, 1)
	err2Ch := make(chan error, 1)

	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := c.FirstAvailableSlot(ctx1, p)
		err1Ch <- err
	}()
	<-started
	go func() {
		defer wg.Done()
		d, err := c.FirstAvailableSlot(context.Background(), p)
		res2Ch <- d
		err2Ch <- err
	}()

	time.Sleep(25 * time.Millisecond)
	cancel1()
	if err := <-err1Ch; err != context.Canceled {
		t.Fatalf("waiter 1 err = %v, want context.Canceled", err)
	}
	close(release)
	if err := <-err2Ch; err != nil {
		t.Fatalf("waiter 2 must not be poisoned by waiter 1 cancel: %v", err)
	}
	if d := <-res2Ch; d != "2026-12-29" {
		t.Fatalf("waiter 2 date = %q, want 2026-12-29", d)
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 (coalesced)", calls.Load())
	}
}

func TestClient_FirstAvailableSlotCancelsWhenLastWaiterLeaves(t *testing.T) {
	upstreamCancelled := make(chan struct{})
	started := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Consume the request body so net/http's HTTP/1.1 server starts its
		// background read and observes the client closing the socket on cancel.
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
		close(upstreamCancelled)
	}))
	defer srv.Close()

	c := NewClient(srv.URL)
	h := 99
	p := SearchPayload{HUnit: &h, ForeasID: 1, SpecialityID: 9, StartDate: "2026-12-23", EndDate: "2027-06-23"}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.FirstAvailableSlot(ctx, p)
		done <- err
	}()
	<-started
	cancel()

	select {
	case <-upstreamCancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream call was not cancelled when the last waiter left")
	}
	if err := <-done; err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
