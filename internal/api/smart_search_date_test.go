package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/angelospk/find_doctors_server/internal/aggregator"
	"github.com/angelospk/find_doctors_server/internal/ministry"
)

// stubSlotClient captures the payload passed to FirstAvailableSlot so a test can
// assert the date window (fromDate/toDate) flows into StartDate/EndDate.
// FastScanner calls FirstAvailableSlot from several goroutines at once, so the
// capture is guarded; the unsynchronised version raced under -race.
type stubSlotClient struct {
	mu              sync.Mutex
	lastSlotPayload ministry.SearchPayload
}

func (s *stubSlotClient) lastPayload() ministry.SearchPayload {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSlotPayload
}

func (s *stubSlotClient) SearchHUnits(_ context.Context, p ministry.SearchPayload) ([]ministry.HUnit, error) {
	hunit := 21
	active := 1
	return []ministry.HUnit{{
		HUnitID:  json.RawMessage(`21`),
		HUnit:    &hunit,
		Name:     "ΤΕΣΤ ΜΟΝΑΔΑ",
		ForeasID: p.ForeasID,
		IsActive: &active,
	}}, nil
}
func (s *stubSlotClient) FirstAvailableSlot(_ context.Context, p ministry.SearchPayload) (string, error) {
	s.mu.Lock()
	s.lastSlotPayload = p
	s.mu.Unlock()
	return "2026-07-15", nil
}
func (s *stubSlotClient) GetSpecialties(context.Context) ([]ministry.Specialty, error) {
	return nil, nil
}
func (s *stubSlotClient) GetSlotsInit(context.Context, ministry.SlotsInitPayload) ([]ministry.SlotGroup, error) {
	return nil, nil
}
func (s *stubSlotClient) GetActualSlots(context.Context, ministry.GetActualSlotsPayload) ([]ministry.ActualSlot, error) {
	return nil, nil
}

func TestHandleSmartSearch_DateWindow(t *testing.T) {
	stub := &stubSlotClient{}
	server := NewServer(aggregator.New(stub))

	req, _ := http.NewRequest("GET", "/api/search?specialtyId=24&fromDate=2026-07-10&toDate=2026-07-20", nil)
	rr := httptest.NewRecorder()
	server.HandleSmartSearch(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if got, want := stub.lastPayload().StartDate, "2026-07-10T00:00:00.000Z"; got != want {
		t.Errorf("StartDate = %q, want %q", got, want)
	}
	// toDate is the exclusive next-day boundary.
	if got, want := stub.lastPayload().EndDate, "2026-07-21T00:00:00.000Z"; got != want {
		t.Errorf("EndDate = %q, want %q", got, want)
	}
}

func TestHandleSmartSearch_DateWindowPreservesOffsetCalendarDate(t *testing.T) {
	stub := &stubSlotClient{}
	server := NewServer(aggregator.New(stub))

	req, _ := http.NewRequest("GET", "/api/search?specialtyId=24&fromDate=2026-07-10T00:00:00%2B02:00&toDate=2026-07-20T00:00:00%2B02:00", nil)
	rr := httptest.NewRecorder()
	server.HandleSmartSearch(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if got, want := stub.lastPayload().StartDate, "2026-07-10T00:00:00.000Z"; got != want {
		t.Errorf("StartDate = %q, want %q", got, want)
	}
	if got, want := stub.lastPayload().EndDate, "2026-07-21T00:00:00.000Z"; got != want {
		t.Errorf("EndDate = %q, want %q", got, want)
	}
}

func TestHandleSmartSearch_NoDateWindowKeepsDefaults(t *testing.T) {
	stub := &stubSlotClient{}
	server := NewServer(aggregator.New(stub))

	req, _ := http.NewRequest("GET", "/api/search?specialtyId=24", nil)
	rr := httptest.NewRecorder()
	server.HandleSmartSearch(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if stub.lastPayload().StartDate == "" || stub.lastPayload().EndDate == "" {
		t.Errorf("expected default StartDate/EndDate, got %q/%q", stub.lastPayload().StartDate, stub.lastPayload().EndDate)
	}
}

func TestHandleSmartSearch_InvalidDate(t *testing.T) {
	stub := &stubSlotClient{}
	server := NewServer(aggregator.New(stub))

	req, _ := http.NewRequest("GET", "/api/search?specialtyId=24&fromDate=notadate", nil)
	rr := httptest.NewRecorder()
	server.HandleSmartSearch(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rr.Code)
	}
}

// countingSlotClient counts upstream first-slot probes.
type countingSlotClient struct {
	stubSlotClient
	probes int
}

func (c *countingSlotClient) FirstAvailableSlot(ctx context.Context, p ministry.SearchPayload) (string, error) {
	c.mu.Lock()
	c.probes++
	c.mu.Unlock()
	return c.stubSlotClient.FirstAvailableSlot(ctx, p)
}

// The same default search twice probes upstream once: the unit-date cache key must not
// change between two requests a moment apart (an untruncated EndDate missed every time).
func TestHandleSmartSearch_RepeatHitsUnitDateCache(t *testing.T) {
	stub := &countingSlotClient{}
	server := NewServer(aggregator.New(stub))
	probes := func() int {
		stub.mu.Lock()
		defer stub.mu.Unlock()
		return stub.probes
	}
	var after []int
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest("GET", "/api/search?specialtyId=24&prefectureId=5", nil)
		rr := httptest.NewRecorder()
		server.HandleSmartSearch(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d", rr.Code)
		}
		after = append(after, probes())
		time.Sleep(3 * time.Millisecond) // a later request, as in real use
	}
	if after[0] == 0 || after[1] != after[0] {
		t.Fatalf("probes after 1st and 2nd search = %v; the 2nd must come from the cache", after)
	}
}
