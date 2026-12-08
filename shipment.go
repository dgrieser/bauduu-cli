package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/dgrieser/bauduu-cli/internal/bauduu"
	"github.com/dgrieser/bauduu-cli/internal/dhl"
	"github.com/dgrieser/bauduu-cli/internal/mail"
)

// trackedShipment links a set at home ("Ausgeliehen") to the parcel it came
// in, found in Bauduu's shipping mail.
type trackedShipment struct {
	LoanID   int       `json:"loan_id"`
	Set      string    `json:"set"`
	Carrier  string    `json:"carrier"`
	Code     string    `json:"code"`
	MailID   string    `json:"mail_id,omitempty"`
	MailDate time.Time `json:"mail_date,omitzero"`
	// Tracking is the last seen DHL state; nil before the first query.
	Tracking *dhl.Shipment `json:"tracking,omitempty"`
	Checked  time.Time     `json:"checked,omitzero"`
	// Tried is the last query, also one that failed; watch paces by it.
	Tried time.Time `json:"tried,omitzero"`
	// Fallback means Tracking comes from dhl.de because the DHL API failed;
	// the API is asked again even after delivery.
	Fallback bool `json:"fallback,omitempty"`
	// Return marks a parcel sent back to Bauduu; Confirmed means DHL or the
	// receipt named Bauduu's address as the recipient.
	Return    bool `json:"return,omitempty"`
	Confirmed bool `json:"confirmed,omitempty"`
}

// trackable reports whether the carrier's tracking can be queried.
func (s *trackedShipment) trackable() bool {
	return strings.EqualFold(s.Carrier, "DHL") || s.Carrier == ""
}

// done means there is nothing left to watch.
func (s *trackedShipment) done() bool {
	return s.Tracking != nil && s.Tracking.Delivered && !s.Fallback
}

// noticeMail is one mail from the shipping sender; Notice is nil when it
// carries no tracking code.
type noticeMail struct {
	mail.Message
	Notice *bauduu.ShippingNotice `json:"notice,omitempty"`
}

func fetchNotices(ctx context.Context, s mailSettings, since time.Time, skip func(string) bool) ([]noticeMail, error) {
	msgs, err := mail.Fetch(ctx, s.Config, mail.Filter{From: s.From, Since: since, Skip: skip})
	if err != nil {
		return nil, err
	}
	out := make([]noticeMail, len(msgs))
	for i, m := range msgs {
		out[i].Message = m
		if n, ok := bauduu.ParseShippingNotice(m.Subject + "\n" + m.Text); ok {
			out[i].Notice = &n
		}
	}
	return out, nil
}

// pendingLoans are the sets at home without a known tracking code.
func pendingLoans(loans []bauduu.Loan, known []trackedShipment) []bauduu.Loan {
	have := make(map[int]bool, len(known))
	for _, s := range known {
		have[s.LoanID] = true
	}
	var out []bauduu.Loan
	for _, l := range loans {
		if l.Active() && !have[l.ID] {
			out = append(out, l)
		}
	}
	return out
}

// mailSince is the first day a shipping mail for the pending loans can
// have been sent; for a loan without a shipping date it is 30 days ago.
func mailSince(pending []bauduu.Loan, now time.Time) time.Time {
	var since time.Time
	for _, l := range pending {
		d := now.AddDate(0, 0, -30)
		if !l.Shipped.IsZero() {
			d = l.Shipped.AddDate(0, 0, -maxMailOffsetDays)
		}
		if since.IsZero() || d.Before(since) {
			since = d
		}
	}
	return since
}

// maxMailOffsetDays is how far the mail date may lie from the shipping date
// the site shows.
const maxMailOffsetDays = 5

// assignNotices links shipping mails to pending loans: each loan gets the
// mail closest to its shipping date, within maxMailOffsetDays. Codes that
// are already tracked are ignored.
func assignNotices(pending []bauduu.Loan, known []trackedShipment, mails []noticeMail) []trackedShipment {
	codes := make(map[string]bool, len(known))
	for _, s := range known {
		codes[s.Code] = true
	}
	type pair struct {
		loan bauduu.Loan
		mail noticeMail
		dist int
	}
	var pairs []pair
	for _, m := range mails {
		if m.Notice == nil || codes[m.Notice.Code] {
			continue
		}
		for _, l := range pending {
			dist := 0
			if !l.Shipped.IsZero() && !m.Date.IsZero() {
				dist = l.Shipped.DaysUntil(m.Date.In(time.Local))
				if dist < 0 {
					dist = -dist
				}
				if dist > maxMailOffsetDays {
					continue
				}
			}
			pairs = append(pairs, pair{l, m, dist})
		}
	}
	// Closest first; on a tie the newer mail wins (a resent notice).
	sort.SliceStable(pairs, func(i, j int) bool {
		if pairs[i].dist != pairs[j].dist {
			return pairs[i].dist < pairs[j].dist
		}
		return pairs[i].mail.Date.After(pairs[j].mail.Date)
	})
	usedLoan := map[int]bool{}
	usedCode := map[string]bool{}
	var out []trackedShipment
	for _, p := range pairs {
		if usedLoan[p.loan.ID] || usedCode[p.mail.Notice.Code] {
			continue
		}
		usedLoan[p.loan.ID] = true
		usedCode[p.mail.Notice.Code] = true
		out = append(out, trackedShipment{
			LoanID:   p.loan.ID,
			Set:      loanLabel(p.loan),
			Carrier:  p.mail.Notice.Carrier,
			Code:     p.mail.Notice.Code,
			MailID:   p.mail.ID,
			MailDate: p.mail.Date,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LoanID > out[j].LoanID })
	return out
}

// trackEnv bundles what shipment tracking needs.
type trackEnv struct {
	mail    *mailSettings // nil: no mailbox configured or disabled
	zip     string
	returns returnSettings // where returns go; Zip is used for their tracking
	// returnsOff skips return tracking, e.g. for broken return settings.
	returnsOff bool
	dhl        *dhl.Client // nil: tracking disabled
	// trackEvery is the least time between two queries of one parcel; 0
	// queries on every run.
	trackEvery time.Duration
	warn       func(error)
	verbose    io.Writer
}

// shipmentUpdate is the outcome of one tracking round.
type shipmentUpdate struct {
	Shipments []trackedShipment
	MailSeen  []string
	Changes   []loanChange
}

// dhlQueriesPerDay is how many DHL queries watch spends per day by default:
// the free API plan allows 250, the rest is left for track and setup.
const dhlQueriesPerDay = 200

// paceSlack lets a run that starts a little early still query.
const paceSlack = 30 * time.Second

// trackInterval spreads a daily budget of queries over the parcels: each
// one is queried at most every 24h × parcels / perDay.
func trackInterval(parcels, perDay int) time.Duration {
	if parcels <= 0 || perDay <= 0 {
		return 0
	}
	return time.Duration(parcels) * 24 * time.Hour / time.Duration(perDay)
}

// due reports whether a parcel may be queried again. Skipped parcels keep
// their last state and are queried in a later run.
func (env *trackEnv) due(s *trackedShipment, now time.Time) bool {
	last := s.Checked
	if s.Tried.After(last) {
		last = s.Tried
	}
	return env.dueSince(s.Code, last, now)
}

// dueSince reports whether a code last queried at last may be queried now.
func (env *trackEnv) dueSince(code string, last, now time.Time) bool {
	if env.trackEvery <= 0 || last.IsZero() || now.Sub(last)+paceSlack >= env.trackEvery {
		return true
	}
	if env.verbose != nil {
		fmt.Fprintf(env.verbose, "DHL %s nicht abgefragt: zuletzt %s, Abstand %s\n", code, last.Local().Format("15:04"), env.trackEvery.Round(time.Second))
	}
	return false
}

// maxMailSeen bounds the remembered mail IDs.
const maxMailSeen = 200

// updateShipments keeps the shipments of sets still at home, looks for
// tracking codes of new ones in the mailbox and queries DHL for every parcel
// not yet delivered. Failures are passed to env.warn; what worked is kept.
func updateShipments(ctx context.Context, env *trackEnv, loans []bauduu.Loan, prev []trackedShipment, seen []string, now time.Time) shipmentUpdate {
	byID := make(map[int]bauduu.Loan, len(loans))
	for _, l := range loans {
		byID[l.ID] = l
	}
	var u shipmentUpdate
	for _, s := range prev {
		if l, ok := byID[s.LoanID]; ok && l.Active() {
			s.Set = loanLabel(l)
			u.Shipments = append(u.Shipments, s)
		}
	}
	u.MailSeen = seen
	seenSet := make(map[string]bool, len(seen))
	for _, id := range seen {
		seenSet[id] = true
	}

	if pending := pendingLoans(loans, u.Shipments); len(pending) > 0 && env.mail != nil {
		mails, err := fetchNotices(ctx, *env.mail, mailSince(pending, now), func(id string) bool { return seenSet[id] })
		if err != nil {
			env.warn(fmt.Errorf("mail: %w", err))
		} else {
			found := assignNotices(pending, u.Shipments, mails)
			assigned := map[string]bool{}
			for _, s := range found {
				assigned[s.MailID] = true
				u.Changes = append(u.Changes, loanChange{
					Title:    "Trackingnummer für " + shortSet(s.Set),
					Line:     fmt.Sprintf("Trackingnummer für %s: %s %s %s", s.Set, orDash(s.Carrier), s.Code, trackingURL(s)),
					Shipment: true,
					Set:      shortSet(s.Set),
					Note:     "Trackingnummer da",
				})
			}
			u.Shipments = append(found, u.Shipments...)
			// Mails without a code or already used need no second look;
			// unassigned notices are retried while a set lacks its code.
			for _, m := range mails {
				if m.ID != "" && (m.Notice == nil || assigned[m.ID]) && !seenSet[m.ID] {
					seenSet[m.ID] = true
					u.MailSeen = append(u.MailSeen, m.ID)
				}
			}
			if len(u.MailSeen) > maxMailSeen {
				u.MailSeen = u.MailSeen[len(u.MailSeen)-maxMailSeen:]
			}
			if env.verbose != nil && len(found) == 0 {
				fmt.Fprintf(env.verbose, "Keine neue Trackingnummer (%d Mails von %s geprüft)\n", len(mails), env.mail.From)
			}
		}
	}

	if env.dhl == nil {
		return u
	}
	for i := range u.Shipments {
		s := &u.Shipments[i]
		if !s.trackable() || s.done() || !env.due(s, now) {
			continue
		}
		cur, err := env.dhl.Track(ctx, s.Code, env.zip)
		s.Tried = now.UTC().Truncate(time.Second)
		if err != nil {
			env.warn(fmt.Errorf("%s (%s): %w", s.Code, shortSet(s.Set), err))
			if cur == nil {
				continue
			}
		}
		u.Changes = append(u.Changes, trackingChanges(s, s.Tracking, cur)...)
		s.Tracking = cur
		s.Fallback = err != nil
		s.Checked = now.UTC().Truncate(time.Second)
	}
	return u
}

// source is where s came from; state of older versions is from dhl.de.
func source(s *dhl.Shipment) string {
	if s.Source == "" {
		return dhl.SourceWeb
	}
	return s.Source
}

// newEvents are the events of cur that old lacks. From the same source,
// that is everything past old's count, so late entries count too. The API
// and dhl.de word and split events differently, so across sources only what
// happened after old's last event is new.
func newEvents(old, cur *dhl.Shipment) []dhl.Event {
	if old == nil || len(old.Events) == 0 {
		return nil
	}
	if source(old) == source(cur) {
		if len(cur.Events) > len(old.Events) {
			return cur.Events[len(old.Events):]
		}
		return nil
	}
	var last time.Time
	for _, e := range old.Events {
		if e.Time.After(last) {
			last = e.Time
		}
	}
	var out []dhl.Event
	for _, e := range cur.Events {
		if e.Time.After(last) {
			out = append(out, e)
		}
	}
	return out
}

// statusChanged reports a new status. Across sources the texts differ, so
// only a later status time or the delivery counts.
func statusChanged(old, cur *dhl.Shipment) bool {
	if cur.Delivered && !old.Delivered {
		return true
	}
	if source(old) != source(cur) {
		return cur.StatusTime.After(old.StatusTime)
	}
	return old.Status != cur.Status || !old.StatusTime.Equal(cur.StatusTime)
}

// trackingChanges describes what is new in cur compared to old: every new
// history event, or the status when the history is not available. The title
// says only where the parcel is; the description has one line per event.
func trackingChanges(s *trackedShipment, old, cur *dhl.Shipment) []loanChange {
	mapEvents(old, cur)
	if old != nil && old.Fingerprint() == cur.Fingerprint() {
		return nil
	}
	var lines []string
	fresh := lateAnnouncementsOut(cur, newEvents(old, cur))
	// A late announcement can be the status too, also the one the API
	// takes from the newest event.
	late := moving(cur) && (cur.Phase == dhl.PhaseAnnounced || dhl.Event{Status: cur.Status}.Announcement())
	switch {
	case len(fresh) > 0:
		for _, e := range fresh {
			lines = append(lines, eventLine(e))
		}
	case late && (old == nil || !moving(old)):
		// The first history behind a late announcement: the newest
		// movement is the news.
		for i := len(cur.Events) - 1; i >= 0; i-- {
			if !cur.Events[i].Announcement() {
				lines = append(lines, eventLine(cur.Events[i]))
				break
			}
		}
	case cur.Status != "" && !late && (old == nil || statusChanged(old, cur)):
		// Without a known history (first query) only the current status
		// is news.
		line := cur.Status
		if !cur.StatusTime.IsZero() {
			line += " (" + cur.StatusTime.Local().Format("02.01. 15:04") + ")"
		}
		lines = append(lines, line)
	case cur.NotFound != "" && (old == nil || old.NotFound != cur.NotFound):
		lines = append(lines, cur.NotFound)
	}
	if w := deliveryWindow(cur); w != "" && !cur.Delivered && (old == nil || !sameWindow(old, cur)) && !slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, w) }) {
		lines = append(lines, "Zustellung voraussichtlich "+w)
	}
	if len(lines) == 0 {
		return nil
	}
	set := shortSet(s.Set)
	if s.Return {
		set = returnLabel(*s)
	}
	desc := fmt.Sprintf("DHL %s (%s):", s.Code, set)
	if len(lines) == 1 {
		desc += " " + lines[0]
	} else {
		desc += "\n" + strings.Join(lines, "\n")
	}
	shown := cur
	if late && cur.Phase == dhl.PhaseAnnounced {
		c := *cur
		c.Phase = dhl.PhaseTransit
		shown = &c
	}
	state := parcelState(shown, lastLocation(old, cur))
	title := "Sendung " + set + " " + state
	if s.Return {
		title = set + " " + state
	}
	switch {
	case cur.Delivered:
		title = "Zugestellt: " + set
	case state == "" && s.Return:
		title = "Neues zur " + set
	case state == "":
		title = "Neues zur Sendung " + set
	}
	return []loanChange{{Title: title, Line: desc, Shipment: true, Set: set, State: state}}
}

// mapEvents brings dhl.de's events in line with the API's: both come from
// the same DHL history and carry the same times, but dhl.de words them
// briefly and names no places. An event of cur from dhl.de that old has at
// the same minute takes old's version: the API's wording and place, also
// when old is from dhl.de and got them from an earlier API answer. So
// switching between the sources neither changes texts nor loses places.
func mapEvents(old, cur *dhl.Shipment) {
	if old == nil || source(cur) != dhl.SourceWeb {
		return
	}
	// Unix minutes: times loaded from the state and parsed from DHL differ
	// in their location, which map keys of time.Time would tell apart.
	// Only one event on each side in a minute is a sure match.
	minute := func(t time.Time) int64 { return t.Unix() / 60 }
	group := func(events []dhl.Event) map[int64][]int {
		m := map[int64][]int{}
		for i, e := range events {
			if !e.Time.IsZero() {
				m[minute(e.Time)] = append(m[minute(e.Time)], i)
			}
		}
		return m
	}
	olds := group(old.Events)
	for k, idx := range group(cur.Events) {
		if o := olds[k]; len(idx) == 1 && len(o) == 1 {
			cur.Events[idx[0]] = old.Events[o[0]]
		}
	}
}

// lateAnnouncementsOut drops announcements DHL adds after the parcel is
// already moving: the label data often comes hours after the first scan,
// which says nothing new.
func lateAnnouncementsOut(cur *dhl.Shipment, fresh []dhl.Event) []dhl.Event {
	if !moving(cur) {
		return fresh
	}
	return slices.DeleteFunc(slices.Clone(fresh), func(e dhl.Event) bool { return e.Announcement() })
}

// moving reports whether DHL has the parcel: an event other than the
// announcement.
func moving(cur *dhl.Shipment) bool {
	return slices.ContainsFunc(cur.Events, func(e dhl.Event) bool { return !e.Announcement() })
}

// lastLocation is the newest place DHL named for the parcel, in cur or,
// when cur names none (dhl.de), in old.
func lastLocation(old, cur *dhl.Shipment) string {
	for _, s := range []*dhl.Shipment{cur, old} {
		if s == nil {
			continue
		}
		var last dhl.Event
		for _, e := range s.Events {
			if e.Location != "" && !e.Time.Before(last.Time) {
				last = e
			}
		}
		if last.Location != "" {
			return last.Location
		}
	}
	return ""
}

// parcelState says in a few words where the parcel is, for titles:
// "unterwegs (Bielefeld)" names the newest place DHL named. It is ""
// when DHL's answer does not tell.
func parcelState(cur *dhl.Shipment, location string) string {
	if cur.Delivered {
		return "zugestellt"
	}
	switch cur.Phase {
	case dhl.PhaseAnnounced:
		return "angekündigt"
	case dhl.PhaseTransit:
		if location != "" {
			return "unterwegs (" + location + ")"
		}
		return "unterwegs"
	case dhl.PhaseOutForDelivery:
		return "in Zustellung"
	case dhl.PhaseFailure:
		return "mit Zustellproblem"
	}
	if cur.NotFound != "" {
		return "bei DHL noch unbekannt"
	}
	return ""
}

func eventLine(e dhl.Event) string {
	var b strings.Builder
	b.WriteString(e.Status)
	var extra []string
	if e.Location != "" {
		extra = append(extra, e.Location)
	}
	if !e.Time.IsZero() {
		extra = append(extra, e.Time.Local().Format("02.01. 15:04"))
	}
	if len(extra) > 0 {
		b.WriteString(" (" + strings.Join(extra, ", ") + ")")
	}
	return b.String()
}

// sameWindow reports whether a and b announce the same delivery window.
// The sources give a day differently (dhl.de with an end, the API
// without), so the window as shown counts.
func sameWindow(a, b *dhl.Shipment) bool {
	return deliveryWindow(a) == deliveryWindow(b)
}

func deliveryWindow(s *dhl.Shipment) string {
	if s.DeliveryFrom.IsZero() {
		return ""
	}
	from := s.DeliveryFrom.Local()
	to := s.DeliveryTo.Local()
	midnight := func(t time.Time) bool { return t.Hour() == 0 && t.Minute() == 0 }
	// A day without hours: midnight, up to the end of that day at most.
	if midnight(from) && (s.DeliveryTo.IsZero() || !to.After(from) || to.Sub(from) >= 23*time.Hour && to.Sub(from) <= 24*time.Hour) {
		return from.Format("02.01.")
	}
	w := from.Format("02.01. 15:04")
	if !s.DeliveryTo.IsZero() && to.After(from) {
		w += "–" + to.Format("15:04")
	}
	return w
}

func trackingURL(s trackedShipment) string {
	if s.trackable() {
		return dhl.TrackingURL(s.Code)
	}
	return ""
}

// shortSet drops the set number from a "Name (12345)" label for titles.
func shortSet(label string) string {
	if i := strings.LastIndex(label, " ("); i > 0 && strings.HasSuffix(label, ")") {
		return label[:i]
	}
	return label
}

// newTrackEnv prepares mailbox and DHL access as far as configured. With
// lenient set, bad mail or postal code settings only cause a warning and turn
// off that part, so watch keeps reporting the loan changes.
func newTrackEnv(opts *options, zipFlag string, noMail, noTracking, lenient bool, verbose io.Writer) (*trackEnv, error) {
	env := &trackEnv{
		warn:    func(err error) { fmt.Fprintln(os.Stderr, "bauduu: warning:", err) },
		verbose: verbose,
	}
	// Broken return settings only turn off following returns; the rest
	// works without them. A broken config file is reported below.
	if cfg, err := readConfig(opts.configPath); err != nil {
		env.returnsOff = true
	} else if env.returns, err = returnSettingsFrom(cfg); err != nil {
		env.returnsOff = true
		if !noMail {
			env.warn(fmt.Errorf("return settings: %w; returns not followed", err))
		}
	}
	if !noMail {
		s, ok, err := loadMailSettings(opts.configPath, opts.timeout)
		switch {
		case err != nil && lenient:
			env.warn(fmt.Errorf("mail settings: %w; mailbox not searched", err))
		case err != nil:
			return nil, fmt.Errorf("mail settings: %w", err)
		case ok:
			env.mail = &s
		}
	}
	if !noTracking {
		zip, err := resolveZip(zipFlag, opts.configPath)
		switch {
		case err != nil && lenient:
			env.warn(fmt.Errorf("%w; DHL queried without postal code", err))
		case err != nil:
			return nil, err
		}
		env.zip = zip
		if env.dhl, err = dhl.New(opts.dhlURL, opts.timeout); err != nil {
			return nil, err
		}
		env.dhl.APIURL = opts.dhlAPIURL
		key, err := resolveAPIKey(opts.configPath)
		switch {
		case err != nil && lenient:
			env.warn(fmt.Errorf("%w; DHL queried without API key", err))
		case err != nil:
			return nil, err
		}
		env.dhl.APIKey = key
	}
	return env, nil
}

func newMailCmd(opts *options) *cobra.Command {
	var days int
	var returns bool
	cmd := &cobra.Command{
		Use:     "mail",
		Aliases: []string{"mails", "versandmails"},
		Short:   "List Bauduu's shipping mails and their tracking codes",
		Long: `mail searches the configured mailbox (see 'bauduu setup mail') for mails from
Bauduu's shipping address and prints their tracking codes. With --returns
it lists DHL's drop-off receipts (default sender packstation@dhl.de, see
return_from in the config) and their Sendungsnummern instead.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := checkOutput(opts); err != nil {
				return err
			}
			s, ok, err := loadMailSettings(opts.configPath, opts.timeout)
			if err != nil {
				return err
			}
			if !ok {
				return errNoMail
			}
			since := time.Now().AddDate(0, 0, -days)
			out := cmd.OutOrStdout()
			if returns {
				receipts, err := fetchReturnMails(cmd.Context(), s, since, nil)
				if err != nil {
					return err
				}
				slices.Reverse(receipts)
				if opts.output == "json" {
					return encodeJSON(out, nonNil(receipts))
				}
				color, width := terminalInfo(out, opts.noColor)
				returnMailsTable(receipts, s.Return.From, days).render(out, color, width)
				return nil
			}
			notices, err := fetchNotices(cmd.Context(), s, since, nil)
			if err != nil {
				return err
			}
			// Newest first, like the site's lists.
			for i, j := 0, len(notices)-1; i < j; i, j = i+1, j-1 {
				notices[i], notices[j] = notices[j], notices[i]
			}
			if opts.output == "json" {
				return encodeJSON(out, nonNil(notices))
			}
			color, width := terminalInfo(out, opts.noColor)
			noticesTable(notices, s.From, days).render(out, color, width)
			return nil
		},
	}
	cmd.Flags().IntVar(&days, "days", 90, "search mails of the last n days")
	cmd.Flags().BoolVar(&returns, "returns", false, "list DHL's drop-off receipts of returns instead")
	return cmd
}

func returnMailsTable(receipts []returnMail, from []string, days int) *table {
	t := &table{
		Title: fmt.Sprintf("Einlieferungsbelege von %s (%d Tage)", strings.Join(from, ", "), days),
		Columns: []column{
			{Title: "Datum"},
			{Title: "Sendungsnummer"},
			{Title: "Betreff", Flex: true, MinWidth: 10, Drop: 1},
		},
	}
	for _, m := range receipts {
		r := t.add(m.Date.Local().Format("2006-01-02 15:04"), strings.Join(m.Codes, ", "), m.Subject)
		if len(m.Codes) == 0 {
			r.Style = ansiDim
		}
	}
	if len(receipts) == 0 {
		t.Footer = append(t.Footer, "Keine Mails gefunden")
	}
	return t
}

func noticesTable(notices []noticeMail, from string, days int) *table {
	t := &table{
		Title: fmt.Sprintf("Versandmails von %s (%d Tage)", from, days),
		Columns: []column{
			{Title: "Datum"},
			{Title: "Versand"},
			{Title: "Trackingnummer"},
			{Title: "Betreff", Flex: true, MinWidth: 10, Drop: 1},
		},
	}
	for _, n := range notices {
		carrier, code := "", ""
		if n.Notice != nil {
			carrier, code = n.Notice.Carrier, n.Notice.Code
		}
		r := t.add(n.Date.Local().Format("2006-01-02 15:04"), carrier, code, n.Subject)
		if n.Notice == nil {
			r.Style = ansiDim
		}
	}
	if len(notices) == 0 {
		t.Footer = append(t.Footer, "Keine Mails gefunden")
	}
	return t
}

type trackFlags struct {
	zip    string
	noMail bool
}

func newTrackCmd(opts *options) *cobra.Command {
	f := &trackFlags{}
	cmd := &cobra.Command{
		Use:     "track [tracking-code...]",
		Aliases: []string{"sendung", "sendungen", "dhl", "tracking"},
		Short:   "Show the DHL tracking of the sets on their way or at home",
		Long: `track shows the DHL shipment status and history.

Without arguments it loads Bisherige Sets, takes every set at home
("Ausgeliehen"), finds its tracking code in the watch state or in Bauduu's
shipping mail (see 'bauduu setup mail') and queries DHL. With arguments it
queries the given tracking codes directly.

Without setup, the data comes from dhl.de, which shows no places and no
recipient. With a key for DHL's API ('bauduu setup dhl') track asks the API,
which names them given the recipient's postal code (--zip, BAUDUU_DHL_ZIP or
'bauduu setup dhl'), and falls back to dhl.de when the API fails.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTrack(cmd.Context(), cmd.OutOrStdout(), opts, f, args)
		},
	}
	cmd.Flags().StringVar(&f.zip, "zip", "", "postal code of the delivery address for the DHL API (default $BAUDUU_DHL_ZIP or dhl_zip from the config)")
	cmd.Flags().BoolVar(&f.noMail, "no-mail", false, "do not search the mailbox for tracking codes")
	return cmd
}

func runTrack(ctx context.Context, out io.Writer, opts *options, f *trackFlags, codes []string) error {
	if err := checkOutput(opts); err != nil {
		return err
	}
	// Explicit codes need no mailbox, so its settings must not get in the way.
	env, err := newTrackEnv(opts, f.zip, f.noMail || len(codes) > 0, false, false, nil)
	if err != nil {
		return err
	}
	var shipments []trackedShipment
	if len(codes) > 0 {
		for _, c := range codes {
			shipments = append(shipments, trackedShipment{Code: strings.ToUpper(strings.TrimSpace(c)), Carrier: "DHL"})
		}
		var errs []error
		for i := range shipments {
			s := &shipments[i]
			cur, err := env.dhl.Track(ctx, s.Code, env.zip)
			if err != nil {
				errs = append(errs, err)
			}
			s.Tracking = cur
		}
		if err := renderShipments(out, opts, shipments, env.dhl.APIKey == ""); err != nil {
			return err
		}
		return errors.Join(errs...)
	}

	creds, err := resolveCredentials(opts.user, opts.configPath, true)
	if err != nil {
		return err
	}
	// Known codes come from the watch state, if there is one.
	var prev, prevReturns []trackedShipment
	var seen, returnSeen, prefixes []string
	var tried map[string]time.Time
	if path := defaultStatePath(creds.User); path != "" {
		if st, err := loadState(path); err == nil && st != nil && strings.EqualFold(st.User, creds.User) {
			prev, seen = st.Shipments, st.MailSeen
			prevReturns, returnSeen, prefixes, tried = st.Returns, st.ReturnMailSeen, st.ReturnPrefixes, st.ReturnTried
		}
	}
	// track always queries, delivered or not.
	for i := range prev {
		prev[i].Tracking = nil
	}
	for i := range prevReturns {
		prevReturns[i].Tracking = nil
	}
	client, err := login(ctx, opts, creds)
	if err != nil {
		return err
	}
	loans, err := client.Loans(ctx)
	if err != nil {
		return err
	}
	var failed []error
	env.warn = func(err error) { failed = append(failed, err) }
	now := time.Now()
	u := updateShipments(ctx, env, loans, prev, seen, now)
	r := updateReturns(ctx, env, loans, prevReturns, returnSeen, prefixes, tried, u.Shipments, now)
	pending := pendingLoans(loans, u.Shipments)
	if err := renderShipments(out, opts, append(r.Returns, u.Shipments...), env.dhl.APIKey == ""); err != nil {
		return err
	}
	if opts.output == "table" {
		for _, l := range pending {
			hint := "keine Versandmail gefunden"
			if env.mail == nil {
				hint = "kein Postfach eingerichtet ('bauduu setup mail')"
			}
			fmt.Fprintf(out, "%s: keine Trackingnummer, %s\n", loanLabel(l), hint)
		}
		if len(u.Shipments) == 0 && len(r.Returns) == 0 && len(pending) == 0 {
			fmt.Fprintln(out, "Kein Set ausgeliehen.")
		}
	}
	return errors.Join(failed...)
}

// renderShipments prints the shipments; apiHint points to the DHL API for
// the details dhl.de does not give out.
func renderShipments(out io.Writer, opts *options, shipments []trackedShipment, apiHint bool) error {
	if opts.output == "json" {
		return encodeJSON(out, nonNil(shipments))
	}
	color, width := terminalInfo(out, opts.noColor)
	for i, s := range shipments {
		if i > 0 {
			fmt.Fprintln(out)
		}
		shipmentTable(s, apiHint).render(out, color, width)
	}
	return nil
}

func shipmentTable(s trackedShipment, apiHint bool) *table {
	title := orDash(s.Carrier) + " " + s.Code
	if s.Set != "" {
		title = s.Set + " · " + title
	}
	if s.Return {
		title = "Rücksendung " + title
	}
	t := &table{
		Title:     title,
		HideEmpty: true,
		Columns:   []column{{Title: "Zeit"}},
	}
	tr := s.Tracking
	// dhl.de gives no places; then the column is left out.
	places := false
	if tr != nil {
		for _, e := range tr.Events {
			places = places || e.Location != ""
		}
	}
	if places {
		t.Columns = append(t.Columns, column{Title: "Ort", Flex: true, MinWidth: 8, Drop: 1})
	}
	t.Columns = append(t.Columns, column{Title: "Status", Flex: true, MinWidth: 20})
	if tr == nil {
		if !s.trackable() {
			t.Footer = append(t.Footer, "Sendungsverfolgung nur für DHL")
		} else {
			t.Footer = append(t.Footer, "Kein DHL-Status abrufbar")
		}
		return t
	}
	for i := len(tr.Events) - 1; i >= 0; i-- {
		e := tr.Events[i]
		when := ""
		if !e.Time.IsZero() {
			when = e.Time.Local().Format("2006-01-02 15:04")
		}
		cells := []string{when, e.Location, e.Status}
		if !places {
			cells = []string{when, e.Status}
		}
		r := t.add(cells...)
		if i < len(tr.Events)-1 {
			r.Style = ansiDim
		}
	}
	status := orDash(tr.Status)
	if tr.MaxProgress > 0 {
		status = progressBar(tr.Progress, tr.MaxProgress) + " " + status
	}
	if !tr.StatusTime.IsZero() {
		status += " (" + tr.StatusTime.Local().Format("2006-01-02 15:04") + ")"
	}
	t.Footer = append(t.Footer, status)
	add := func(label, value string) {
		if value != "" {
			t.Footer = append(t.Footer, label+": "+value)
		}
	}
	if w := deliveryWindow(tr); w != "" && !tr.Delivered {
		add("Zustellung voraussichtlich", w)
	}
	if !tr.Delivered {
		add("Nächster Schritt", tr.NextStep)
	}
	add("Produkt", tr.Product)
	add("Absender", tr.Sender)
	if tr.Recipient != "" {
		add("Adressiert an", strings.Join(nonEmpty(tr.Recipient, tr.Destination), ", "))
	} else {
		add("Ziel", tr.Destination)
	}
	add("Zugestellt an", tr.DeliveredTo)
	add("DHL", tr.NotFound)
	if s.Return && !s.Confirmed {
		t.Footer = append(t.Footer, "Empfänger nicht bestätigt (DHL nennt ihn nicht)")
	}
	if apiHint && source(tr) == dhl.SourceWeb && tr.NotFound == "" {
		t.Footer = append(t.Footer, "Orte und Empfänger nur über die DHL-API: 'bauduu setup dhl'")
	}
	t.Footer = append(t.Footer, tr.URL)
	return t
}

func nonEmpty(v ...string) []string {
	var out []string
	for _, s := range v {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func progressBar(n, total int) string {
	n = min(max(n, 0), total)
	return strings.Repeat("■", n) + strings.Repeat("□", total-n)
}

func checkOutput(opts *options) error {
	if opts.output != "table" && opts.output != "json" {
		return fmt.Errorf("unknown output format %q (want table or json)", opts.output)
	}
	return nil
}

func encodeJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
