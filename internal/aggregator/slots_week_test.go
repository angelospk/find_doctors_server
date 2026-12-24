package aggregator

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/angelospk/find_doctors_server/internal/ministry"
)

func TestGetWeeklySlots_OneInitSharedCacheAndTimeFilter(t *testing.T) {
	var initCalls, actualCalls atomic.Int32
	mock := &MockMinistryClient{
		GetSlotsInitFunc: func(_ context.Context, p ministry.SlotsInitPayload) ([]ministry.SlotGroup, error) {
			initCalls.Add(1)
			if p.StartDate != "2026-12-28T00:00:00.000Z" || p.EndDate != "2027-01-03T23:59:59.000Z" {
				t.Errorf("unexpected init range: %s .. %s", p.StartDate, p.EndDate)
			}
			// 2026-12-28 is Monday (1), 2026-12-30 is Wednesday (3).
			return []ministry.SlotGroup{
				{Day: 1, GroupID: 10, GroupColor: "success"},
				{Day: 2, GroupID: 11, GroupColor: "disabled"},
				{Day: 3, GroupID: 12, GroupColor: "warning"},
			}, nil
		},
		GetActualSlotsFunc: func(_ context.Context, p ministry.GetActualSlotsPayload) ([]ministry.ActualSlot, error) {
			actualCalls.Add(1)
			if p.GroupID == 10 {
				return []ministry.ActualSlot{{RVTime: "08:00", RVDate: "2026-12-28T08:00:00.000Z"}}, nil
			}
			return []ministry.ActualSlot{{RVTime: "13:00", RVDate: "2026-12-30T13:00:00.000Z"}}, nil
		},
	}

	agg := New(mock)
	pref := 5
	all, err := agg.GetWeeklySlots(context.Background(), 7, 1, &pref, 9, "2026-12-28", 7, GranularSlotsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all.Slots) != 2 || all.FailedGroups != 0 {
		t.Fatalf("got %+v, want 2 slots and 0 failedGroups", all)
	}
	if initCalls.Load() != 1 || actualCalls.Load() != 2 {
		t.Fatalf("calls init=%d actual=%d, want 1 and 2", initCalls.Load(), actualCalls.Load())
	}

	// Time-of-day filter reads the exact same cached week (no upstream calls).
	afternoon, err := agg.GetWeeklySlots(context.Background(), 7, 1, &pref, 9, "2026-12-28", 7, GranularSlotsOptions{TimeOfDay: "afternoon"})
	if err != nil {
		t.Fatal(err)
	}
	if len(afternoon.Slots) != 1 || afternoon.Slots[0].Time != "13:00" {
		t.Fatalf("afternoon slots = %+v, want only 13:00", afternoon.Slots)
	}
	if initCalls.Load() != 1 || actualCalls.Load() != 2 {
		t.Fatalf("expected cache hit; calls init=%d actual=%d", initCalls.Load(), actualCalls.Load())
	}
}

func TestGetDoctorWeeklySlots_PartialFailureNotCached(t *testing.T) {
	var initCalls atomic.Int32
	var failOnce atomic.Bool
	failOnce.Store(true)
	mock := &MockMinistryClient{
		GetSlotsInitFunc: func(_ context.Context, p ministry.SlotsInitPayload) ([]ministry.SlotGroup, error) {
			initCalls.Add(1)
			return []ministry.SlotGroup{
				{Day: 1, GroupID: 1, GroupColor: "success"},
				{Day: 3, GroupID: 2, GroupColor: "success"},
			}, nil
		},
		GetActualSlotsFunc: func(_ context.Context, p ministry.GetActualSlotsPayload) ([]ministry.ActualSlot, error) {
			if p.IAmka == nil || *p.IAmka != "12345678901" || len(p.DDate) != 10 {
				t.Errorf("bad doctor payload: %+v", p)
			}
			if p.GroupID == 2 && failOnce.CompareAndSwap(true, false) {
				return nil, errors.New("boom")
			}
			return []ministry.ActualSlot{{RVTime: "10:00", RVDate: p.DDate}}, nil
		},
	}

	agg := New(mock)
	pref := 5
	res1, err := agg.GetDoctorWeeklySlots(context.Background(), "12345678901", 19, &pref, 9, "2026-12-28", 7)
	if err != nil {
		t.Fatal(err)
	}
	if res1.FailedGroups != 1 || len(res1.FailedDates) != 1 || res1.FailedDates[0] != "2026-12-30" {
		t.Fatalf("res1 = %+v, want 1 failed group on 2026-12-30", res1)
	}

	// Partial result was not cached, so retry fetches both cleanly and caches.
	res2, err := agg.GetDoctorWeeklySlots(context.Background(), "12345678901", 19, &pref, 9, "2026-12-28", 7)
	if err != nil {
		t.Fatal(err)
	}
	if res2.FailedGroups != 0 || len(res2.Slots) != 2 || initCalls.Load() != 2 {
		t.Fatalf("res2 = %+v initCalls=%d, want 2 slots and 2 initCalls", res2, initCalls.Load())
	}

	// Third call hits cache.
	_, err = agg.GetDoctorWeeklySlots(context.Background(), "12345678901", 19, &pref, 9, "2026-12-28", 7)
	if err != nil || initCalls.Load() != 2 {
		t.Fatalf("expected cache hit on 3rd call, err=%v initCalls=%d", err, initCalls.Load())
	}
}

func TestFastScanner_PerProbeTimeoutAndWideningCache(t *testing.T) {
	var mu sync.Mutex
	calls := map[int]int{}
	mock := &MockMinistryClient{
		FirstAvailableSlotFunc: func(ctx context.Context, p ministry.SearchPayload) (string, error) {
			mu.Lock()
			calls[*p.HUnit]++
			mu.Unlock()
			if *p.HUnit == 2 {
				<-ctx.Done()
				return "", ctx.Err()
			}
			return "2026-12-29", nil
		},
	}
	agg := New(mock).WithProbeTimeout(60 * time.Millisecond)
	h1, h2, pref5 := 1, 2, 5
	units := []ministry.HUnit{
		{HUnit: &h1, ForeasID: 1, Prefecture: &pref5},
		{HUnit: &h2, ForeasID: 1, Prefecture: &pref5},
	}
	start := time.Now()
	res := agg.FastScanner(context.Background(), units, ministry.SearchPayload{
		SpecialityID: 9,
		PrefectureID: &pref5,
		StartDate:    "2026-12-23T10:00:00.000Z",
		EndDate:      "2027-06-23T10:00:00.000Z",
	})
	if time.Since(start) > time.Second {
		t.Fatalf("FastScanner took too long: %s", time.Since(start))
	}
	if len(res) != 2 {
		t.Fatalf("got %d results, want 2", len(res))
	}
	for _, r := range res {
		if *r.HUnit.HUnit == 1 && (!r.ScanOK || r.FirstDate == nil || *r.FirstDate != "2026-12-29") {
			t.Fatalf("unit 1 = %+v, want scanOk=true 2026-12-29", r)
		}
		if *r.HUnit.HUnit == 2 && r.ScanOK {
			t.Fatalf("unit 2 timed out, want scanOk=false: %+v", r)
		}
	}

	// Widening (pref=nil) with the same 15-minute window hits unitDates for unit 1,
	// while retrying timed-out unit 2.
	agg.FastScanner(context.Background(), units, ministry.SearchPayload{
		SpecialityID: 9,
		PrefectureID: nil,
		StartDate:    "2026-12-23T10:00:00.000Z",
		EndDate:      "2027-06-23T10:00:00.000Z",
	})
	mu.Lock()
	defer mu.Unlock()
	if calls[1] != 1 {
		t.Fatalf("unit 1 probed %d times, want 1 (widening cache hit)", calls[1])
	}
	if calls[2] != 2 {
		t.Fatalf("unit 2 probed %d times, want 2 (timeout not cached)", calls[2])
	}
}

func TestGetWeeklySlots_SundayGroupMatchesOnlySunday(t *testing.T) {
	var mu sync.Mutex
	got := map[int][]string{}
	var badDay []string
	mock := &MockMinistryClient{
		GetSlotsInitFunc: func(_ context.Context, _ ministry.SlotsInitPayload) ([]ministry.SlotGroup, error) {
			return []ministry.SlotGroup{
				{Day: 0, GroupID: 20, GroupColor: "success"},
				{Day: 1, GroupID: 21, GroupColor: "success"},
			}, nil
		},
		GetActualSlotsFunc: func(_ context.Context, p ministry.GetActualSlotsPayload) ([]ministry.ActualSlot, error) {
			d, err := ParseFlexibleDate(p.DDate)
			if err != nil || p.Day != int(d.Weekday()) {
				mu.Lock()
				badDay = append(badDay, p.DDate)
				mu.Unlock()
			}
			mu.Lock()
			got[p.GroupID] = append(got[p.GroupID], p.DDate[:10])
			mu.Unlock()
			return nil, nil
		},
	}
	agg := New(mock)
	if _, err := agg.GetWeeklySlots(context.Background(), 7, 1, nil, 9, "2026-12-28", 7, GranularSlotsOptions{}); err != nil {
		t.Fatal(err)
	}
	if len(badDay) != 0 {
		t.Fatalf("payload day did not match date weekday for %v", badDay)
	}
	if len(got[20]) != 1 || got[20][0] != "2027-01-03" {
		t.Fatalf("Sunday group dates = %v, want only 2027-01-03", got[20])
	}
	if len(got[21]) != 1 || got[21][0] != "2026-12-28" {
		t.Fatalf("Monday group dates = %v, want only 2026-12-28", got[21])
	}
}

func TestGetWeeklySlots_PreservesCalendarDateForOffsetRFC3339(t *testing.T) {
	var initStart, initEnd string
	mock := &MockMinistryClient{
		GetSlotsInitFunc: func(_ context.Context, p ministry.SlotsInitPayload) ([]ministry.SlotGroup, error) {
			initStart, initEnd = p.StartDate, p.EndDate
			return nil, nil
		},
	}
	agg := New(mock)
	res, err := agg.GetWeeklySlots(context.Background(), 7, 1, nil, 9, "2026-12-28T00:00:00+02:00", 7, GranularSlotsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.StartDate != "2026-12-28" {
		t.Fatalf("res.StartDate = %q, want 2026-12-28", res.StartDate)
	}
	if initStart != "2026-12-28T00:00:00.000Z" || initEnd != "2027-01-03T23:59:59.000Z" {
		t.Fatalf("init range = %s .. %s, want 2026-12-28..2027-01-03", initStart, initEnd)
	}
}
