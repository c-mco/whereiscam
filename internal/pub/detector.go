package pub

import (
	"fmt"
	"math"
	"math/rand"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"whereis.cam/internal/homeassistant"
)

// Detector determines whether the tracked person is currently at a pub zone.
type Detector struct {
	personEntity string
	minDwellTime time.Duration
	random       *rand.Rand
	lines        *LineStore
	// workZones are the zone entity IDs or names that count as work.
	workZones []string
	// busyCalendars are calendar entities whose "on" state (an event is
	// happening now) means Cam is busy. Only the on/off state is read: an
	// event's title, place and people never leave Home Assistant's answer.
	busyCalendars map[string]bool
	now           func() time.Time

	// early is a visit Cam confirmed by hand before the walk-by filter
	// passed (ConfirmNow). It only matches that one stay: the same zone and
	// the same arrival time.
	earlyMu sync.Mutex
	early   PendingVisit
}

// PendingVisit is a pub zone Cam is in that the walk-by filter hasn't
// confirmed yet.
type PendingVisit struct {
	Name     string
	EntityID string
	// Since is when Cam's tracker entered the zone (person last_changed).
	Since time.Time
	// ConfirmsAt is when the walk-by filter will confirm it by itself.
	ConfirmsAt time.Time
}

// PubIcons are the Home Assistant zone icons that mark a pub. A zone is a pub
// if, and only if, its icon is one of these: names, entity IDs and sizes play
// no part. To add a pub, give its zone one of these icons in Home Assistant;
// to keep a zone off the site, give it any other icon.
var PubIcons = map[string]bool{
	"mdi:glass-mug":           true,
	"mdi:glass-mug-variant":   true,
	"mdi:beer":                true,
	"mdi:beer-outline":        true,
	"mdi:glass-pint-outline":  true,
	"mdi:glass-wine":          true,
	"mdi:glass-cocktail":      true,
	"mdi:glass-tulip":         true,
	"mdi:glass-stange":        true,
	"mdi:glass-flute":         true,
	"mdi:bottle-wine":         true,
	"mdi:bottle-wine-outline": true,
	"mdi:liquor":              true,
	"mdi:keg":                 true,
}

// NewDetector initializes a detector for the given person entity.
func NewDetector(personEntity string) *Detector {
	return &Detector{
		personEntity: strings.ToLower(strings.TrimSpace(personEntity)),
		minDwellTime: 5 * time.Minute,
		random:       rand.New(rand.NewSource(time.Now().UnixNano())),
		lines:        NewLineStore(),
		now:          time.Now,
	}
}

// SetLineStore makes the detector take its "not at a pub" lines from store.
func (d *Detector) SetLineStore(store *LineStore) {
	if store != nil {
		d.lines = store
	}
}

// Lines returns the store the detector reads its lines from.
func (d *Detector) Lines() *LineStore { return d.lines }

// SetWorkZones sets the zones (entity IDs or names) where Cam is at work.
func (d *Detector) SetWorkZones(zones []string) {
	d.workZones = d.workZones[:0]
	for _, z := range zones {
		if z = strings.ToLower(strings.TrimSpace(z)); z != "" {
			d.workZones = append(d.workZones, z)
		}
	}
}

// SetBusyCalendars sets the calendar entities that mark Cam as busy while
// one of their events is on. Entities that aren't calendar.* are ignored.
func (d *Detector) SetBusyCalendars(ids []string) {
	d.busyCalendars = map[string]bool{}
	for _, id := range ids {
		id = strings.ToLower(strings.TrimSpace(id))
		if strings.HasPrefix(id, "calendar.") {
			d.busyCalendars[id] = true
		}
	}
}

// SetClock replaces time.Now, for tests.
func (d *Detector) SetClock(now func() time.Time) { d.now = now }

// Detect analyzes states and returns the current Pub status.
func (d *Detector) Detect(states []homeassistant.EntityState) Status {
	now := d.now()

	var person *homeassistant.EntityState
	zonesByID := make(map[string]homeassistant.EntityState)
	busy := false

	for i := range states {
		st := &states[i]
		id := strings.ToLower(st.EntityID)
		if strings.EqualFold(st.EntityID, d.personEntity) {
			person = st
		} else if strings.HasPrefix(id, "zone.") {
			zonesByID[id] = *st
		} else if d.busyCalendars[id] && calendarBusy(*st) {
			busy = true
		}
	}

	// 1. Dynamically identify all pub zones in Home Assistant
	pubZones := make(map[string]homeassistant.EntityState)
	for id, z := range zonesByID {
		if d.isPubZone(z) {
			pubZones[id] = z
		}
	}

	// Build sorted summary of all tracked pubs
	trackedPubs := make([]PubSummary, 0, len(pubZones))
	for _, z := range pubZones {
		lat, _ := z.Latitude()
		lon, _ := z.Longitude()
		name := z.FriendlyName()
		mapURL := fmt.Sprintf("https://www.google.com/maps/search/?api=1&query=%s+Brunswick", url.QueryEscape(name))
		if lat != 0 && lon != 0 {
			mapURL = fmt.Sprintf("https://www.google.com/maps/search/?api=1&query=%f,%f", lat, lon)
		}
		trackedPubs = append(trackedPubs, PubSummary{
			Name:      name,
			EntityID:  z.EntityID,
			Latitude:  lat,
			Longitude: lon,
			Address:   ResolvePubAddress(name),
			MapURL:    mapURL,
		})
	}
	sort.Slice(trackedPubs, func(i, j int) bool {
		return strings.ToLower(trackedPubs[i].Name) < strings.ToLower(trackedPubs[j].Name)
	})

	if person == nil {
		return Status{
			AtPub:       false,
			Headline:    "Cam's not at a pub. Weird.",
			Subtext:     "Tracker signal not found. He might be off the grid.",
			TrackedPubs: trackedPubs,
			CheckedAt:   now,
		}
	}

	// 2. Pick the one pub zone Cam is in. Neighbouring pubs (e.g. The Vic and
	// Inner North, ~100 m apart) can overlap once GPS accuracy is counted, so
	// the choice must be deterministic rather than whichever zone a map
	// iteration happens to visit first.
	if pubZone, ok := d.selectPubZone(*person, pubZones); ok {
		pubName := pubZone.FriendlyName()
		lat, _ := pubZone.Latitude()
		lon, _ := pubZone.Longitude()

		// A zone without coordinates gets address-based directions. Never
		// fall back to Cam's own GPS fix: the site only ever shows where the
		// pub is, not where he is.
		address := ResolvePubAddress(pubName)

		since := person.LastChanged
		if since.IsZero() {
			since = now
		}
		dwell := now.Sub(since)
		if dwell < 0 {
			dwell = 0
		}

		// Walk-by filter: if dwell time has not reached the threshold, Cam is just walking past
		// (unless he has confirmed this stay himself with ConfirmNow).
		if d.minDwellTime <= 0 || dwell >= d.minDwellTime || d.confirmedEarly(pubZone.EntityID, since) {
			duration := formatDuration(dwell)
			directions := BuildDirectionsByAddress(pubName, address)
			if lat != 0 || lon != 0 {
				directions = BuildDirections(pubName, lat, lon)
			}

			// Confirmed pub visit (dwell time >= minDwellTime)
			return Status{
				AtPub: true,
				Pub: &Pub{
					Name:      pubName,
					EntityID:  pubZone.EntityID,
					Latitude:  lat,
					Longitude: lon,
					Address:   address,
					Icon:      pubZone.Icon(),
					Since:     since,
					Duration:  duration,
					ArrivedAt: formatClockTime(since),
				},
				Headline:    "Cam is at the pub!",
				Subtext:     fmt.Sprintf("Pints are pouring at %s. Pull up a stool and join him!", pubName),
				Directions:  directions,
				TrackedPubs: trackedPubs,
				CheckedAt:   now,
			}
		}
	}

	// Not at a pub
	return Status{
		AtPub:       false,
		Headline:    "Cam's not at a pub. Weird.",
		Subtext:     d.dynamicNotAtPubSubtext(trackedPubs, d.context(now, *person, zonesByID, busy)),
		TrackedPubs: trackedPubs,
		CheckedAt:   now,
	}
}

// PendingVisit reports the pub zone Cam is in when the walk-by filter hasn't
// confirmed it yet and he hasn't confirmed it himself. It picks the zone the
// same way Detect does.
func (d *Detector) PendingVisit(states []homeassistant.EntityState) (PendingVisit, bool) {
	if d.minDwellTime <= 0 {
		return PendingVisit{}, false
	}
	var person *homeassistant.EntityState
	pubZones := make(map[string]homeassistant.EntityState)
	for i := range states {
		st := &states[i]
		id := strings.ToLower(st.EntityID)
		if strings.EqualFold(st.EntityID, d.personEntity) {
			person = st
		} else if strings.HasPrefix(id, "zone.") && d.isPubZone(*st) {
			pubZones[id] = *st
		}
	}
	if person == nil || person.LastChanged.IsZero() {
		return PendingVisit{}, false
	}
	zone, ok := d.selectPubZone(*person, pubZones)
	if !ok {
		return PendingVisit{}, false
	}
	since := person.LastChanged
	if d.now().Sub(since) >= d.minDwellTime || d.confirmedEarly(zone.EntityID, since) {
		return PendingVisit{}, false
	}
	return PendingVisit{
		Name:       zone.FriendlyName(),
		EntityID:   zone.EntityID,
		Since:      since,
		ConfirmsAt: since.Add(d.minDwellTime),
	}, true
}

// ConfirmNow skips the walk-by filter for this one visit: from now on Detect
// reports Cam at the visit's pub, as if he'd been there long enough. A new
// stay (another zone, or the same zone entered again) is filtered as usual.
func (d *Detector) ConfirmNow(v PendingVisit) {
	d.earlyMu.Lock()
	d.early = PendingVisit{Name: v.Name, EntityID: strings.ToLower(v.EntityID), Since: v.Since}
	d.earlyMu.Unlock()
}

func (d *Detector) confirmedEarly(zoneID string, since time.Time) bool {
	d.earlyMu.Lock()
	defer d.earlyMu.Unlock()
	return d.early.EntityID != "" && d.early.EntityID == strings.ToLower(zoneID) && d.early.Since.Equal(since)
}

// MinDwellTime is how long Cam must be in a pub zone before it counts.
func (d *Detector) MinDwellTime() time.Duration { return d.minDwellTime }

// isPubZone reports whether a zone is a pub: its icon is one of PubIcons.
func (d *Detector) isPubZone(zone homeassistant.EntityState) bool {
	return PubIcons[strings.ToLower(strings.TrimSpace(zone.Icon()))]
}

// selectPubZone returns the single pub zone the person is in, choosing the
// same zone every time for the same input:
//  1. The zone Home Assistant itself put the person in (person state).
//  2. Otherwise, of the zones listed in in_zones / the zone's persons list,
//     the one whose centre is closest to the person's GPS fix, then the
//     smaller radius, then entity ID.
func (d *Detector) selectPubZone(person homeassistant.EntityState, pubZones map[string]homeassistant.EntityState) (homeassistant.EntityState, bool) {
	ids := make([]string, 0, len(pubZones))
	for id := range pubZones {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	pState := strings.ToLower(strings.TrimSpace(person.State))
	for _, id := range ids {
		z := pubZones[id]
		if pState == strings.ToLower(z.FriendlyName()) || pState == id || pState == strings.TrimPrefix(id, "zone.") {
			return z, true
		}
	}

	var candidates []homeassistant.EntityState
	for _, id := range ids {
		if d.personAtZone(person, pubZones[id]) {
			candidates = append(candidates, pubZones[id])
		}
	}
	if len(candidates) == 0 {
		return homeassistant.EntityState{}, false
	}

	pLat, okLat := person.Latitude()
	pLon, okLon := person.Longitude()
	hasFix := okLat && okLon && !(pLat == 0 && pLon == 0)

	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		if hasFix {
			da, okA := zoneDistance(a, pLat, pLon)
			db, okB := zoneDistance(b, pLat, pLon)
			if okA != okB {
				return okA
			}
			if okA && da != db {
				return da < db
			}
		}
		ra, okRA := a.Radius()
		rb, okRB := b.Radius()
		if okRA && okRB && ra != rb {
			return ra < rb
		}
		return strings.ToLower(a.EntityID) < strings.ToLower(b.EntityID)
	})
	return candidates[0], true
}

// zoneDistance is the distance in metres from (lat, lon) to the zone centre.
func zoneDistance(zone homeassistant.EntityState, lat, lon float64) (float64, bool) {
	zLat, okLat := zone.Latitude()
	zLon, okLon := zone.Longitude()
	if !okLat || !okLon || (zLat == 0 && zLon == 0) {
		return 0, false
	}
	return haversineMetres(lat, lon, zLat, zLon), true
}

func haversineMetres(lat1, lon1, lat2, lon2 float64) float64 {
	const earthRadius = 6371000.0
	p1 := lat1 * math.Pi / 180
	p2 := lat2 * math.Pi / 180
	dp := (lat2 - lat1) * math.Pi / 180
	dl := (lon2 - lon1) * math.Pi / 180
	h := math.Sin(dp/2)*math.Sin(dp/2) + math.Cos(p1)*math.Cos(p2)*math.Sin(dl/2)*math.Sin(dl/2)
	return 2 * earthRadius * math.Asin(math.Sqrt(h))
}

// personAtZone checks if the person is inside the given zone.
func (d *Detector) personAtZone(person, zone homeassistant.EntityState) bool {
	zid := strings.ToLower(zone.EntityID)
	zname := strings.ToLower(zone.FriendlyName())
	pState := strings.ToLower(strings.TrimSpace(person.State))

	// Direct state match (HA sets person state to zone friendly name)
	if pState == zname || pState == zid || pState == strings.TrimPrefix(zid, "zone.") {
		return true
	}

	// InZones attribute check
	if person.IsInZone(zone.EntityID) || person.IsInZone(zid) {
		return true
	}

	// Zone's persons list check
	if zone.HasPerson(person.EntityID) || zone.HasPerson(d.personEntity) {
		return true
	}

	return false
}

// calendarBusy reports whether a calendar entity has a timed event on now.
// It reads the on/off state and the all_day flag (an all-day event, like a
// birthday, doesn't make Cam busy) and nothing else: an event's title,
// description, place and people are never read.
func calendarBusy(st homeassistant.EntityState) bool {
	if !strings.EqualFold(st.State, "on") {
		return false
	}
	allDay, _ := st.Attributes["all_day"].(bool)
	return !allDay
}

// lineContext is what the "not at a pub" line can take into account.
type lineContext struct {
	now    time.Time
	atWork bool
	busy   bool
}

func (d *Detector) context(now time.Time, person homeassistant.EntityState, zones map[string]homeassistant.EntityState, busy bool) lineContext {
	return lineContext{now: now, atWork: d.atWork(person, zones), busy: busy}
}

// atWork reports whether Cam is in one of the work zones.
func (d *Detector) atWork(person homeassistant.EntityState, zones map[string]homeassistant.EntityState) bool {
	if len(d.workZones) == 0 {
		return false
	}
	pState := strings.ToLower(strings.TrimSpace(person.State))
	for _, want := range d.workZones {
		if pState == want || "zone."+pState == want {
			return true
		}
		for id, z := range zones {
			if id != want && "zone."+want != id && strings.ToLower(z.FriendlyName()) != want {
				continue
			}
			if d.personAtZone(person, z) {
				return true
			}
		}
	}
	return false
}

func (d *Detector) dynamicNotAtPubSubtext(trackedPubs []PubSummary, ctx lineContext) string {
	quips, contextual := d.lines.pick(ctx.now, ctx.atWork, ctx.busy)
	if contextual {
		return quips[d.random.Intn(len(quips))]
	}
	if len(quips) == 0 {
		// Every general line switched off: fall back to the built-in ones.
		quips, _ = NewLineStore().pick(ctx.now, false, false)
	}

	count := len(trackedPubs)
	if count > 0 {
		quips = append(quips,
			fmt.Sprintf("Scanning %d tracked locals in real time.", count),
			fmt.Sprintf("Taps are pouring at %d locals, but Cam is MIA.", count),
		)
		if count >= 2 {
			p1 := trackedPubs[0].Name
			p2 := trackedPubs[d.random.Intn(count-1)+1].Name
			quips = append(quips,
				fmt.Sprintf("Not at %s, not at %s. Where could he be?", p1, p2),
			)
		}
	}

	idx := d.random.Intn(len(quips))
	return quips[idx]
}

// OffDutyLine picks a "not at a pub" line the way the page does on an
// ordinary evening off: the general and date lines, never the work or busy
// ones. Stealth mode uses it so it can't be told apart from a night in.
func (d *Detector) OffDutyLine(trackedPubs []PubSummary) string {
	return d.dynamicNotAtPubSubtext(trackedPubs, lineContext{now: d.now()})
}

func formatDuration(d time.Duration) string {
	if d < time.Minute {
		return "just arrived"
	}
	if d < time.Hour {
		mins := int(d.Minutes())
		return fmt.Sprintf("%dm", mins)
	}
	hours := int(d.Hours())
	mins := int(d.Minutes()) % 60
	if mins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh %dm", hours, mins)
}

var melbourneLoc *time.Location

func init() {
	var err error
	melbourneLoc, err = time.LoadLocation("Australia/Melbourne")
	if err != nil {
		melbourneLoc = time.FixedZone("AEDT", 11*60*60)
	}
}

func formatClockTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(melbourneLoc).Format("3:04 PM MST")
}

// FormatClockTime renders t as a Melbourne wall-clock time with zone label
// (e.g. "7:30 PM AEDT"), matching the detector's own arrival times.
func FormatClockTime(t time.Time) string {
	return formatClockTime(t)
}

// ResolvePubAddress returns the street address for known Brunswick pubs or a sensible fallback.
func ResolvePubAddress(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	switch {
	case strings.Contains(lower, "grandview"):
		return "47 Pearson St, Brunswick West"
	case strings.Contains(lower, "coconspirators"):
		return "377 Victoria St, Brunswick"
	case strings.Contains(lower, "foreigner"):
		return "102-104 Victoria St, Brunswick"
	case strings.Contains(lower, "the union") || lower == "union":
		return "109 Union St, Brunswick"
	case strings.Contains(lower, "the vic") || strings.Contains(lower, "victoria hotel"):
		return "380 Victoria St, Brunswick"
	case strings.Contains(lower, "inner north"):
		return "10A Russell St, Brunswick"
	case strings.Contains(lower, "rocky ridge"):
		return "130 Barkly St, Brunswick East"
	default:
		return name + ", Brunswick VIC"
	}
}

// SetMinDwellTime configures the minimum duration the person must reside in a pub zone
// before confirming they are at the pub (filtering out walk-bys).
func (d *Detector) SetMinDwellTime(dur time.Duration) {
	d.minDwellTime = dur
}

// PersonEntity returns the configured entity ID being tracked.
func (d *Detector) PersonEntity() string {
	return d.personEntity
}
