package aggregator

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/angelospk/find_doctors_server/internal/ministry"
)

const (
	slotsWeekTTL        = 3 * time.Minute
	slotsWeekCacheMax   = 512
	slotsWeekMaxDays    = 7
	slotsWeekMaxWorkers = 6
)

// WeeklySlotsResult is the response envelope for weekly slot lookups.
type WeeklySlotsResult struct {
	Slots        []GranularSlot `json:"slots"`
	StartDate    string         `json:"startDate"`
	Days         int            `json:"days"`
	FailedGroups int            `json:"failedGroups"`
	FailedDates  []string       `json:"failedDates"`
}

type slotsWeekEntry struct {
	slots   []GranularSlot
	expires time.Time
}

type slotsWeekCache struct {
	mu   sync.Mutex
	m    map[string]slotsWeekEntry
	keys []string // insertion order for bounded FIFO eviction
}

func (c *slotsWeekCache) get(key string, now time.Time) ([]GranularSlot, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || now.After(e.expires) {
		return nil, false
	}
	return append([]GranularSlot(nil), e.slots...), true
}

func (c *slotsWeekCache) put(key string, slots []GranularSlot, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]slotsWeekEntry{}
	}
	// Sweep expired entries.
	kept := c.keys[:0]
	for _, k := range c.keys {
		e, ok := c.m[k]
		if !ok || now.After(e.expires) {
			delete(c.m, k)
			continue
		}
		kept = append(kept, k)
	}
	c.keys = kept
	if _, exists := c.m[key]; !exists {
		for len(c.m) >= slotsWeekCacheMax && len(c.keys) > 0 {
			oldest := c.keys[0]
			c.keys = c.keys[1:]
			delete(c.m, oldest)
		}
		c.keys = append(c.keys, key)
	}
	c.m[key] = slotsWeekEntry{
		slots:   append([]GranularSlot(nil), slots...),
		expires: now.Add(slotsWeekTTL),
	}
}

func clampWeekDays(days int) int {
	if days <= 0 {
		return slotsWeekMaxDays
	}
	if days > slotsWeekMaxDays {
		return slotsWeekMaxDays
	}
	return days
}

func weekDateList(startDay time.Time, days int) []time.Time {
	out := make([]time.Time, days)
	for i := 0; i < days; i++ {
		out[i] = startDay.AddDate(0, 0, i)
	}
	return out
}

// calendarStartDayUTC returns midnight UTC for the calendar date as written in t,
// without shifting it through t's zone into UTC. A date like 2026-12-28T00:00:00+02:00
// must stay 2026-12-28, not become 2026-12-27.
func calendarStartDayUTC(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

func filterSlotsByTime(slots []GranularSlot, timeOfDay string) []GranularSlot {
	if timeOfDay == "" {
		return slots
	}
	out := make([]GranularSlot, 0, len(slots))
	for _, s := range slots {
		if slotInTimeWindow(s.Time, timeOfDay) {
			out = append(out, s)
		}
	}
	return out
}

func slotsWeekKey(identity string, foreasID, specialtyID int, prefID, cDoorID *int, startDay string, days int) string {
	pref := "-"
	if prefID != nil {
		pref = strconv.Itoa(*prefID)
	}
	cdoor := "-"
	if cDoorID != nil {
		cdoor = strconv.Itoa(*cDoorID)
	}
	return identity + "|" + strconv.Itoa(foreasID) + "|" + strconv.Itoa(specialtyID) + "|" + pref + "|" + cdoor + "|" + startDay + "|" + strconv.Itoa(days)
}

// GetWeeklySlots fetches up to 7 days of slots for a health unit using ONE
// GetSlotsInit call and GetActualSlots only for active groups in the window.
// Complete (error-free) results are cached for 3 minutes without timeOfDay so
// probes and slot views share the same entry.
func (a *Aggregator) GetWeeklySlots(ctx context.Context, hunitID, foreasID int, prefID *int, specialtyID int, startDate string, days int, opts GranularSlotsOptions) (WeeklySlotsResult, error) {
	parsed, err := ParseFlexibleDate(startDate)
	if err != nil {
		return WeeklySlotsResult{}, fmt.Errorf("invalid date format: %w", err)
	}
	days = clampWeekDays(days)
	startDay := calendarStartDayUTC(parsed)
	startISO := startDay.Format("2006-01-02")
	cacheKey := slotsWeekKey("h:"+strconv.Itoa(hunitID), foreasID, specialtyID, prefID, opts.CDoorID, startISO, days)

	if cached, ok := a.slotsWeeks.get(cacheKey, time.Now()); ok {
		return WeeklySlotsResult{
			Slots:       filterSlotsByTime(cached, opts.TimeOfDay),
			StartDate:   startISO,
			Days:        days,
			FailedDates: []string{},
		}, nil
	}

	dates := weekDateList(startDay, days)
	endDay := dates[len(dates)-1].Add(23*time.Hour + 59*time.Minute + 59*time.Second)

	groups, err := a.client.GetSlotsInit(ctx, ministry.SlotsInitPayload{
		StartDate:    startDay.Format("2006-01-02T15:04:05.000Z"),
		EndDate:      endDay.Format("2006-01-02T15:04:05.000Z"),
		SpecialityID: specialtyID,
		PrefectureID: prefID,
		HUnit:        &hunitID,
		ForeasID:     foreasID,
		CDoorID:      opts.CDoorID,
	})
	if err != nil {
		return WeeklySlotsResult{}, err
	}

	pID := 0
	if prefID != nil {
		pID = *prefID
	}

	res := a.fetchWeeklyActualSlots(ctx, groups, dates, startISO, days, func(d time.Time, g ministry.SlotGroup) ministry.GetActualSlotsPayload {
		return ministry.GetActualSlotsPayload{
			Day:          int(d.Weekday()),
			DDate:        d.Format("2006-01-02T15:04:05.000Z"),
			GroupID:      g.GroupID,
			HUnit:        &hunitID,
			Foreas:       foreasID,
			SpecialityID: specialtyID,
			PrefectureID: pID,
			CDoorID:      opts.CDoorID,
		}
	})
	if res.FailedGroups == 0 && ctx.Err() == nil {
		a.slotsWeeks.put(cacheKey, res.Slots, time.Now())
	}
	res.Slots = filterSlotsByTime(res.Slots, opts.TimeOfDay)
	return res, nil
}

// GetDoctorWeeklySlots mirrors GetWeeklySlots for a private ΕΟΠΥΥ doctor keyed
// by ΑΜΚΑ (i_amka).
func (a *Aggregator) GetDoctorWeeklySlots(ctx context.Context, amka string, foreasID int, prefID *int, specialtyID int, startDate string, days int) (WeeklySlotsResult, error) {
	parsed, err := ParseFlexibleDate(startDate)
	if err != nil {
		return WeeklySlotsResult{}, fmt.Errorf("invalid date format: %w", err)
	}
	days = clampWeekDays(days)
	startDay := calendarStartDayUTC(parsed)
	startISO := startDay.Format("2006-01-02")
	cacheKey := slotsWeekKey("a:"+amka, foreasID, specialtyID, prefID, nil, startISO, days)

	if cached, ok := a.slotsWeeks.get(cacheKey, time.Now()); ok {
		return WeeklySlotsResult{
			Slots:       cached,
			StartDate:   startISO,
			Days:        days,
			FailedDates: []string{},
		}, nil
	}

	dates := weekDateList(startDay, days)
	endDay := dates[len(dates)-1].Add(23*time.Hour + 59*time.Minute + 59*time.Second)

	groups, err := a.client.GetSlotsInit(ctx, ministry.SlotsInitPayload{
		StartDate:    startDay.Format("2006-01-02T15:04:05.000Z"),
		EndDate:      endDay.Format("2006-01-02T15:04:05.000Z"),
		SpecialityID: specialtyID,
		PrefectureID: prefID,
		ForeasID:     foreasID,
		IAmka:        &amka,
	})
	if err != nil {
		return WeeklySlotsResult{}, err
	}

	pID := 0
	if prefID != nil {
		pID = *prefID
	}

	res := a.fetchWeeklyActualSlots(ctx, groups, dates, startISO, days, func(d time.Time, g ministry.SlotGroup) ministry.GetActualSlotsPayload {
		// getactualslots wants a date-only ddate for i_amka doctors.
		return ministry.GetActualSlotsPayload{
			Day:          int(d.Weekday()),
			DDate:        d.Format("2006-01-02"),
			GroupID:      g.GroupID,
			Foreas:       foreasID,
			SpecialityID: specialtyID,
			PrefectureID: pID,
			IAmka:        &amka,
		}
	})
	if res.FailedGroups == 0 && ctx.Err() == nil {
		a.slotsWeeks.put(cacheKey, res.Slots, time.Now())
	}
	return res, nil
}

func (a *Aggregator) fetchWeeklyActualSlots(
	ctx context.Context,
	groups []ministry.SlotGroup,
	dates []time.Time,
	startISO string,
	days int,
	buildPayload func(time.Time, ministry.SlotGroup) ministry.GetActualSlotsPayload,
) WeeklySlotsResult {
	type task struct {
		date    time.Time
		dateISO string
		group   ministry.SlotGroup
	}
	var tasks []task
	for _, g := range groups {
		if g.GroupColor == "" || g.GroupColor == "disabled" {
			continue
		}
		for _, d := range dates {
			// Ministry day 0 is Sunday (not a wildcard), matching Go's Weekday.
			if g.Day != int(d.Weekday()) {
				continue
			}
			tasks = append(tasks, task{date: d, dateISO: d.Format("2006-01-02"), group: g})
		}
	}

	if len(tasks) == 0 {
		return WeeklySlotsResult{
			Slots:       []GranularSlot{},
			StartDate:   startISO,
			Days:        days,
			FailedDates: []string{},
		}
	}

	sem := make(chan struct{}, slotsWeekMaxWorkers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	allSlots := make([]GranularSlot, 0)
	failedGroups := 0
	failedDateSet := map[string]struct{}{}

	for _, t := range tasks {
		wg.Add(1)
		go func(tk task) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				mu.Lock()
				failedGroups++
				failedDateSet[tk.dateISO] = struct{}{}
				mu.Unlock()
				return
			}

			slots, err := a.client.GetActualSlots(ctx, buildPayload(tk.date, tk.group))
			if err != nil {
				a.logger.Warn("weekly actual slots fetch failed", "group_id", tk.group.GroupID, "date", tk.dateISO, "error", err)
				mu.Lock()
				failedGroups++
				failedDateSet[tk.dateISO] = struct{}{}
				mu.Unlock()
				return
			}

			mapped := make([]GranularSlot, 0, len(slots))
			for _, s := range slots {
				rvDate := s.RVDate
				if rvDate == "" {
					rvDate = tk.dateISO
				}
				mapped = append(mapped, GranularSlot{
					HUnitID:   s.HUnitID,
					Time:      s.RVTime,
					Date:      rvDate,
					DayOfWeek: int(tk.date.Weekday()),
					DocName:   s.DocName,
					Address:   s.Address,
					City:      s.City,
					GroupID:   tk.group.GroupID,
					Comments:  fmt.Sprintf("%s %s", deref(s.Comments), deref(s.Comments2)),
					RVTName:   s.RVTName,
				})
			}

			mu.Lock()
			allSlots = append(allSlots, mapped...)
			mu.Unlock()
		}(t)
	}

	wg.Wait()

	sort.Slice(allSlots, func(i, j int) bool {
		di, dj := day(allSlots[i].Date), day(allSlots[j].Date)
		if di != dj {
			return di < dj
		}
		if allSlots[i].Time != allSlots[j].Time {
			return allSlots[i].Time < allSlots[j].Time
		}
		return allSlots[i].GroupID < allSlots[j].GroupID
	})

	failedDates := make([]string, 0, len(failedDateSet))
	for d := range failedDateSet {
		failedDates = append(failedDates, d)
	}
	sort.Strings(failedDates)

	return WeeklySlotsResult{
		Slots:        allSlots,
		StartDate:    startISO,
		Days:         days,
		FailedGroups: failedGroups,
		FailedDates:  failedDates,
	}
}
