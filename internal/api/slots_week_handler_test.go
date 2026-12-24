package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/angelospk/find_doctors_server/internal/aggregator"
	"github.com/angelospk/find_doctors_server/internal/ministry"
)

type weeklyStubClient struct {
	stubSlotClient
}

func (w *weeklyStubClient) GetSlotsInit(_ context.Context, _ ministry.SlotsInitPayload) ([]ministry.SlotGroup, error) {
	return []ministry.SlotGroup{{Day: 1, GroupID: 10, GroupColor: "success"}}, nil
}

func (w *weeklyStubClient) GetActualSlots(_ context.Context, p ministry.GetActualSlotsPayload) ([]ministry.ActualSlot, error) {
	return []ministry.ActualSlot{{RVTime: "09:30", RVDate: p.DDate, DocName: "DOC"}}, nil
}

func TestHandleSlotsWeek_HospitalAndDoctor(t *testing.T) {
	srv := NewServer(aggregator.New(&weeklyStubClient{}))

	// Hospital weekly slots
	req := httptest.NewRequest("GET", "/api/hospitals/7/slots-week?specialtyId=9&startDate=2026-12-28&days=7&prefectureId=5", nil)
	req.SetPathValue("hunitId", "7")
	rr := httptest.NewRecorder()
	srv.HandleHospitalSlotsWeek(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("hospital slots-week status %d: %s", rr.Code, rr.Body.String())
	}
	var body struct {
		Data []aggregator.GranularSlot `json:"data"`
		Meta struct {
			StartDate    string   `json:"startDate"`
			Days         int      `json:"days"`
			FailedGroups int      `json:"failedGroups"`
			FailedDates  []string `json:"failedDates"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Data) != 1 || body.Meta.Days != 7 || body.Meta.FailedGroups != 0 || body.Meta.StartDate != "2026-12-28" {
		t.Fatalf("unexpected hospital response: %+v", body)
	}

	// Doctor weekly slots
	req2 := httptest.NewRequest("GET", "/api/doctors/12345678901/slots-week?specialtyId=9&startDate=2026-12-28", nil)
	req2.SetPathValue("amka", "12345678901")
	rr2 := httptest.NewRecorder()
	srv.HandleDoctorSlotsWeek(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("doctor slots-week status %d: %s", rr2.Code, rr2.Body.String())
	}

	// Validation: bad days
	req3 := httptest.NewRequest("GET", "/api/hospitals/7/slots-week?specialtyId=9&startDate=2026-12-28&days=14", nil)
	req3.SetPathValue("hunitId", "7")
	rr3 := httptest.NewRecorder()
	srv.HandleHospitalSlotsWeek(rr3, req3)
	if rr3.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for days=14, got %d", rr3.Code)
	}
}

func TestPriorityMiddleware(t *testing.T) {
	var got ministry.Priority
	h := PriorityMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = ministry.PriorityFromContext(r.Context())
	}))

	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if got != ministry.PriorityInteractive {
		t.Fatalf("default priority = %v, want interactive", got)
	}

	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("X-Priority", "background")
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got != ministry.PriorityBackground {
		t.Fatalf("background header priority = %v, want background", got)
	}
}
