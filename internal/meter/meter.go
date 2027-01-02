// Package meter finds how much page cache a cgroup needs by evicting a little and counting what comes back.
//
// A measurement is a series of rounds. Each evicts a share of the cache, waits one horizon, and compares how much was
// read back with how much the cache shrank. Cold cache does not come back, so rounds continue. Once most of what is
// evicted returns, the cache that remains is what the cgroup uses within a horizon, and the meter settles.
package meter

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/kyleseneker/refault/internal/cgroup"
)

// Config sets how a measurement trades speed for disturbance.
type Config struct {
	// Horizon is how long memory may sit unused before it counts as not needed.
	Horizon time.Duration
	// FirstStep, MinStep and MaxStep are the share of the cache that a round evicts.
	FirstStep, MinStep, MaxStep float64
	// Returned is the share of a round's eviction that has to come back for the round to count as a bounce.
	Returned float64
	// Confirm is the number of bounces in a row that settle the measurement.
	Confirm int
	// MaxRounds ends a measurement that does not settle.
	MaxRounds int
	// StallBudget is the extra share of time that tasks may wait for memory or IO before a round stops evicting. It is a
	// share of the time that a round evicts, so that one slow read does not use it up. With 1, stalls do not matter.
	StallBudget float64
	// Burst is the most hot cache, in bytes, that a round may evict at once to reach what the kernel evicts last.
	Burst uint64
}

// DefaultConfig measures memory unused for a minute.
func DefaultConfig() Config {
	return Config{
		Horizon: time.Minute, FirstStep: 0.10, MinStep: 0.05, MaxStep: 0.25,
		Returned: 0.5, Confirm: 3, MaxRounds: 30, StallBudget: 0.05, Burst: 128 << 20,
	}
}

const (
	minCache = 4 << 20 // less cache than this is not worth a round
	minEvict = 1 << 20
	// evictPart is the part of a horizon over which a round evicts: a quarter.
	evictPart = 4
	// constrainedShare is the share of its cache that a cgroup re-reads per horizon, undisturbed, when it is short of memory.
	constrainedShare = 0.10
	// maxStall is the share of time that tasks may wait before the first eviction. Above it, too little time is left in
	// which a wait that an eviction causes would show, and data that is slow to come back would pass for cold.
	maxStall = 0.9
	// longestWait is the most horizons to wait for what a round has evicted, on a disk that is slow to bring it back.
	longestWait = 5
	// hiddenShare is the share of the cache that may go untested without casting doubt on the result.
	hiddenShare = 0.10
	// readahead is how much file data the kernel usually reads for one major fault.
	readahead = 128 << 10
	// recentRounds is how far back an unsettled measurement looks for the largest cache.
	recentRounds = 10
)

// Phase is where a measurement stands.
type Phase string

// A measurement starts in Baseline, alternates between Evict and Watch, and ends in one of the other three.
const (
	Baseline    Phase = "baseline"
	Evict       Phase = "evict"
	Watch       Phase = "watch"
	Settled     Phase = "settled"
	Unsettled   Phase = "unsettled"   // use kept changing, or stalls got in the way: the need is a high estimate
	Constrained Phase = "constrained" // already short of memory before any eviction: the need is above the current use
)

// Done reports whether the measurement has ended.
func (p Phase) Done() bool { return p == Settled || p == Unsettled || p == Constrained }

// Status is the progress of a measurement and, once it is done, its result.
type Status struct {
	Phase    Phase
	Rounds   int
	Evicted  uint64    // bytes taken from the cgroup over the measurement
	Returned uint64    // bytes the cgroup read back
	Cache    uint64    // bytes of cache needed, once done
	Slack    Slack     // the part of Cache that was never offered for eviction
	Burst    uint64    // the Config.Burst that would have tested Slack.Mapped; zero if none is known to
	Finished time.Time // when it ended
}

// Slack is cache that counts as needed though it could not be tested, in bytes, by the reason why. The need may be lower
// by up to the total.
type Slack struct {
	Mapped uint64 // mapped data that no eviction reached: it may be in use or not
	New    uint64 // new data that has not had its turn for eviction: a log, or a burst whose room the next one needs
	Room   uint64 // room on top for a burst like the largest that was seen, which is not in the cache any more
}

// Total is the sum of the parts.
func (s Slack) Total() uint64 { return s.Mapped + s.New + s.Room }

// Need is the memory the cgroup needs given a current sample. It holds only for a finished measurement.
func (s Status) Need(now cgroup.Sample) uint64 {
	if s.Phase == Constrained {
		return now.Current
	}
	return now.Fixed() + s.Cache // which may be more than there is now: what was evicted to measure may not be back yet
}

// Meter is one measurement. It does no IO: Step takes a sample and says how much to reclaim, and Reclaimed takes another
// right after that.
type Meter struct {
	cfg    Config
	status Status

	last  cgroup.Sample // the latest, from a step or right after a reclaim
	mark  cgroup.Sample // start of the current phase
	round cgroup.Sample // start of the current round
	late  cgroup.Sample // when a round was first found to refill even after its horizon

	step      float64  // share of the cache to evict per round
	refill    float64  // most to evict on top of that to keep up with new data, as a share of the cache
	target    uint64   // bytes to evict this round
	asked     uint64   // bytes asked for this round
	behind    bool     // the target is too low to keep up with new data
	digging   bool     // this round is a burst
	overspent bool     // this round went over the stall budget
	regrown   uint64   // bytes that were mapped again this round
	taken     uint64   // bytes that were evicted this round, but not while refault evicted
	bounces   float64  // bounces in a row, of which those that stalls cut short count for less
	agreed    float64  // the same, but a round that took no more than what had piled up does not end the row
	mapped    bool     // mapped data was among what returned in those
	had       uint64   // most cache at the start of any round
	tried     bool     // there has been a burst that stalls did not cut short
	sure      Status   // the result that the rounds before a burst out of doubt agree on
	refuted   bool     // that burst has found more data that is not used
	dug       bool     // a burst has found nothing cold
	missed    bool     // the last burst has evicted no mapped data
	front     uint64   // cache that is not mapped, as judged before the first burst
	queued    uint64   // the part of front that was new data still waiting for its turn
	held      []uint64 // cache at the end of each round
	least     uint64   // smallest cache at the end of a round
	piled     float64  // bytes of new data since then
	uncut     uint64   // most cache before a round that was slowed

	ahead  float64         // bytes to evict until all that was in the cache at the start has been offered; below zero once past it
	added  float64         // bytes of new data since the start, which queue behind that
	inflow float64         // bytes per second of cache that is new, not read back
	recent []cgroup.Sample // the samples of the last horizon, and the one before them
	most   float64         // most bytes of new data that any one horizon has brought
	quiet  []float64       // cache at the end of each round, less the new data that came after its eviction
	reread float64         // bytes per second read back before the first eviction
	stall  float64         // share of time stalled before the first eviction
}

// New starts a measurement.
func New(cfg Config) *Meter {
	return &Meter{cfg: cfg, step: cfg.FirstStep, refill: cfg.MaxStep, status: Status{Phase: Baseline}}
}

// Status returns the progress so far.
func (m *Meter) Status() Status { return m.status }

// Step advances the measurement and returns the number of bytes to reclaim now.
func (m *Meter) Step(s cgroup.Sample) uint64 {
	if m.last.Time.IsZero() {
		m.mark, m.last = s, s
	}
	m.regrown += s.Mapped - min(m.last.Mapped, s.Mapped)
	m.taken += s.Evicted - m.last.Evicted
	m.arrive(s)
	defer func() { m.last = s }()

	waited := m.waited(s)
	if !waited && m.late.Time.IsZero() && m.refilling(s) && s.Time.Sub(m.mark.Time) >= m.cfg.Horizon {
		m.late = s
	}
	switch {
	case m.status.Phase == Evict:
		return m.evict(s)
	case m.status.Phase == Baseline && waited:
		m.baseline(s)
	case m.status.Phase == Watch && waited:
		m.judge(s)
	}
	return 0
}

// waited reports whether the wait that follows the start or an eviction ends with s.
//
// That takes a horizon, but longer while what was evicted is still on its way back from a slow disk, if it would pass for
// cold otherwise: a burst can evict more than the disk reads in a horizon, the cache of the round that settles a
// measurement is the result, and a cache that is too small for another round ends one. To wait in every round would make
// a measurement beside other jobs on the disk very long, and so would to wait for a small cache more than once.
func (m *Meter) waited(s cgroup.Sample) bool {
	decides := m.status.Phase == Watch && (m.digging || m.agreed+1 >= float64(m.cfg.Confirm))
	again := !m.late.Time.IsZero() && m.late.Time.Before(m.mark.Time)
	coming := m.refilling(s) && !again || decides && m.returning(s)
	return m.status.Phase != Evict && s.Time.Sub(m.mark.Time) >= m.cfg.Horizon && (!coming || m.tooLong(s))
}

// tooLong reports whether the wait for what a round has evicted is over even if that is still on its way back.
func (m *Meter) tooLong(s cgroup.Sample) bool {
	return s.Time.Sub(m.mark.Time) >= longestWait*m.cfg.Horizon
}

// Reclaimed notes what a reclaim has left. By the next step, data in constant use is back as if it had never been gone.
func (m *Meter) Reclaimed(s cgroup.Sample) { m.last = s }

// Stop ends a measurement early, without a result. Its status then includes what the round under way has cost so far.
func (m *Meter) Stop() Status {
	if m.status.Phase == Evict || m.status.Phase == Watch {
		m.charge(m.last)
	}
	return m.status
}

// charge adds the cost of the current round up to s to the status, and returns it: the bytes that were evicted, and
// those that were read back on top of what the cgroup reads back undisturbed.
func (m *Meter) charge(s cgroup.Sample) (evicted, returned float64) {
	evicted = float64(s.Evicted - m.round.Evicted)
	reread := float64(s.Refaulted - m.round.Refaulted)
	returned = max(0, reread-m.reread*s.Time.Sub(m.round.Time).Seconds())
	m.status.Evicted += uint64(evicted)
	m.status.Returned += uint64(returned)
	return evicted, returned
}

// arrive notes how much new data the last horizon has brought, if that is more than any horizon before it.
func (m *Meter) arrive(s cgroup.Sample) {
	m.recent = append(m.recent, s)
	for len(m.recent) > 1 && s.Time.Sub(m.recent[1].Time) >= m.cfg.Horizon {
		m.recent = m.recent[1:]
	}
	m.most = max(m.most, arrived(m.recent[0], s))
}

// baseline ends the wait that shows how the cgroup behaves undisturbed.
func (m *Meter) baseline(s cgroup.Sample) {
	elapsed := s.Time.Sub(m.mark.Time).Seconds()
	// What comes back although nothing was evicted was evicted before, perhaps by another measurement. That will end.
	reread := min(float64(s.Refaulted-m.mark.Refaulted), float64(s.Evicted-m.mark.Evicted))
	m.reread = reread / elapsed
	m.ahead = float64(m.mark.Cache()) - float64(s.Evicted-m.mark.Evicted)
	m.added = arrived(m.mark, s)
	m.inflow = m.added / elapsed
	m.stall = s.Stalled(m.mark)
	blind := m.stall > maxStall && m.cfg.StallBudget < 1
	switch {
	case short(reread, 1, s):
		m.finish(Constrained, s)
	case s.Cache() < minCache && m.most < minCache && (!blind || !readBack(m.mark, s)):
		m.finish(Settled, s)
	case blind:
		m.finish(Unsettled, s)
	default:
		m.begin(s)
	}
}

// short reports whether a cgroup that re-read n bytes in some horizons, for no doing of refault, is short of memory.
func short(n, horizons float64, s cgroup.Sample) bool {
	return n > minCache && n > constrainedShare*horizons*float64(s.Cache())
}

func (m *Meter) begin(s cgroup.Sample) {
	m.status.Phase = Evict
	m.status.Rounds++
	m.round, m.mark = s, s
	m.had = max(m.had, s.Cache())
	m.asked, m.regrown, m.taken, m.overspent, m.digging = 0, 0, 0, false, false
	// A cgroup that streams new data through its cache refills it during the round. Evict that much on top.
	cache := float64(s.Cache())
	refill, most := m.inflow*(m.cfg.Horizon+m.cfg.Horizon/evictPart).Seconds(), m.refill*cache
	m.behind = refill > most && m.refill < 1
	m.target = min(max(uint64(m.step*cache+min(refill, most)), minEvict), s.Cache())
}

// dig begins a round that evicts, at once, all the data that is not mapped and a step more.
//
// The multi-generational LRU evicts data used through read() before mapped data, however idle that is, and puts it back
// behind the mapped data when it returns. Small steps go round in the hot data for ever and never reach the cold.
//
// A burst is a test of the mapped data only. What is in front counts as the rounds before have left it, because some of
// that may take longer than a horizon to come back.
func (m *Meter) dig(s cgroup.Sample) {
	if m.hidden(s) == 0 { // only out of doubt, so there is a result to keep
		now := m.status
		m.finish(Settled, s)
		m.sure, m.status = m.status, now
	}
	m.front, m.queued = max(m.front, front(s)), max(m.queued, m.waiting(s))
	m.begin(s)
	m.digging = true
	m.target = min(front(s)+uint64(m.cfg.MaxStep*float64(s.Cache())), s.Cache())
}

// front is the cache that the kernel may evict before any mapped data.
func front(s cgroup.Sample) uint64 { return s.Cache() - min(s.Mapped, s.Cache()) }

// untested reports whether mapped data may not be used after all, and a burst can show that.
func (m *Meter) untested(s cgroup.Sample) bool {
	return !m.missed && m.cfg.Burst > 0 && front(s) <= m.cfg.Burst && (m.hidden(s) > 0 || m.doubtful(s))
}

// hidden is the mapped data that the bounces so far say nothing about, because none of it was evicted.
func (m *Meter) hidden(s cgroup.Sample) uint64 {
	if m.mapped || m.dug {
		return 0
	}
	return worthTesting(float64(s.Mapped), s)
}

// doubtful reports whether mapped data counts as used only because some of it returned in the bounces so far, while the
// cache as a whole has shrunk. Then there was data that is not used, as a rule, and more of that can be left: since Linux
// 7.2 the multi-generational LRU now and then evicts mapped data in use before mapped data that is not. In tests, one
// burst was enough to find that.
func (m *Meter) doubtful(s cgroup.Sample) bool {
	lost := float64(m.had) - float64(s.Cache())
	return !m.tried && worthTesting(float64(s.Mapped), s) > 0 && worthTesting(lost, s) > 0
}

// waiting is the new data, such as a log, that counts as used only because it queues behind all that was there before.
//
// Evicting everything to reach it does not pay. Of data used every few minutes, as in a database, so little is back
// within a horizon that the need would come out far too low.
func (m *Meter) waiting(s cgroup.Sample) uint64 { return worthTesting(m.added+min(0, m.ahead), s) }

// worthTesting is the part of the cache that n bytes make up, or zero if they are too few to cast doubt on a result.
func worthTesting(n float64, s cgroup.Sample) uint64 {
	if n < max(minCache, hiddenShare*float64(s.Cache())) {
		return 0
	}
	return min(uint64(n), s.Cache())
}

// evict spreads the round's target over a part of the horizon, or evicts it at once when digging.
func (m *Meter) evict(s cgroup.Sample) uint64 {
	if m.overBudget(s) {
		m.overspent = true
		m.status.Phase, m.mark = Watch, s
		return 0
	}
	progress := min(1, float64(s.Time.Sub(m.round.Time))/float64(m.cfg.Horizon/evictPart))
	if m.digging || progress == 1 {
		progress = 1
		m.status.Phase, m.mark = Watch, s
	}
	due := uint64(progress*float64(m.target)) - m.asked
	m.asked += due
	return due
}

// overBudget reports whether tasks have waited longer in this round than it may make them wait.
func (m *Meter) overBudget(s cgroup.Sample) bool {
	elapsed := s.Time.Sub(m.round.Time)
	return m.extraStall(m.round, s)*elapsed.Seconds() > m.cfg.StallBudget*max(elapsed, m.cfg.Horizon/evictPart).Seconds()
}

// extraStall is the share of the time from a to b that tasks waited because of the measurement. A wait does not show
// while another task waits anyway, so that is more than what shows.
func (m *Meter) extraStall(a, b cgroup.Sample) float64 {
	return (b.Stalled(a) - m.stall) / (1 - m.stall)
}

// returning reports whether tasks still wait for data that this round has evicted.
func (m *Meter) returning(s cgroup.Sample) bool {
	i := len(m.recent) - 1
	for s.Time.Sub(m.recent[i].Time) < m.cfg.Horizon/evictPart {
		i--
	}
	return m.extraStall(m.recent[i], s) > m.cfg.StallBudget
}

// refilling reports whether the cache may be too small for another round only because tasks still wait for what this one
// has taken. The kernel can take far more than it is asked to, and another round would find nothing to take.
func (m *Meter) refilling(s cgroup.Sample) bool {
	return m.status.Phase == Watch && s.Cache() < minCache && m.returning(s)
}

// readBack reports whether the kernel has read back more from a to b than a stray fault makes it read.
func readBack(a, b cgroup.Sample) bool { return b.Refaulted-a.Refaulted > readahead }

// judge ends a round one horizon after its last eviction, or later if data is still on its way back.
func (m *Meter) judge(s cgroup.Sample) {
	elapsed := s.Time.Sub(m.round.Time).Seconds()
	evicted, returned := m.charge(s)
	reread := float64(s.Refaulted - m.round.Refaulted)
	// A limit or the node takes data in use too, so the cgroup has become short of memory. What is left is not its need.
	// The kernel can evict far more than it is asked to, and with many CPUs its counters can lag. Neither may look like that.
	taken := min(float64(m.taken), evicted-float64(m.asked))
	if short(min(taken, reread), elapsed/m.cfg.Horizon.Seconds(), s) {
		m.finish(Constrained, s)
		return
	}
	shrunk := float64(m.round.Cache()) - float64(s.Cache())
	added := arrived(m.round, s)
	m.inflow = added / elapsed
	m.added += added
	m.ahead -= evicted
	m.held = append(m.held, s.Cache())
	m.quiet = append(m.quiet, float64(m.counted(s))-arrived(m.mark, s))

	// On fast storage the kernel reads ahead of the process, which then hardly ever has to wait for a fault.
	viaMapping := min(reread, max(float64(s.MajorFaults-m.round.MajorFaults)*readahead, float64(m.regrown)))
	// Judged by what the cache lost and not by the eviction counter, new data that passes through does not count.
	share := 1.0 // when next to nothing can be evicted, all that is left is in use
	lost := shrunk + returned
	kept := lost <= float64(m.asked)/10
	if !kept {
		share = min(1, returned/lost)
	}
	// Unless stalls ended the round before it could show that. They may come from other jobs on the same disk.
	untested := m.overspent && (evicted < minEvict || kept && returned < m.cfg.Returned*evicted)
	if m.digging && !m.overspent {
		m.ahead, m.tried = math.Inf(-1), true
		cold := max(0, float64(m.round.Mapped)-float64(s.Mapped))
		share = 1
		if m.missed = cold+viaMapping < minCache; !m.missed {
			share = viaMapping / (cold + viaMapping)
			m.dug = share >= m.cfg.Returned
		}
	}
	switch {
	case kept && m.behind:
		// The cache is no smaller because new data came in as fast. That says nothing about the rest, so evict more.
		m.refill = min(m.refill*2, 1)
	case untested:
	case share >= m.cfg.Returned:
		tested := 1.0
		if m.overspent {
			tested = min(1, evicted/float64(m.target))
		}
		m.bounced(tested, viaMapping >= returned/2)
	default:
		m.progressed(share, shrunk <= m.piled && m.asSmall(s))
	}
	m.pile(s, added)
	m.slowed(s, evicted > 2*float64(m.asked))
	m.next(s)
}

// pile notes the n bytes of new data that came in this round. Once the cache is smaller than ever, none counts as piled up.
func (m *Meter) pile(s cgroup.Sample, n float64) {
	if m.piled += n; m.status.Rounds == 1 || s.Cache() <= m.least {
		m.least, m.piled = s.Cache(), 0
	}
}

// asSmall reports whether the cache is about as small as it was at the end of any round.
func (m *Meter) asSmall(s cgroup.Sample) bool {
	return worthTesting(math.Abs(float64(s.Cache())-float64(m.least)), s) == 0
}

// slowed makes the next round small if stalls cut this one short. Such a round may have taken data in use. So may one that
// ends while tasks still wait, if the kernel took far more than it was asked to or left too little for another round. The
// cache from before is then the least to report without a result.
func (m *Meter) slowed(s cgroup.Sample, tookMore bool) {
	if m.overspent {
		m.step = m.cfg.MinStep
	}
	if m.overspent || tookMore && m.returning(s) || m.refilling(s) {
		m.uncut = max(m.uncut, m.round.Cache())
	}
}

// bounced notes a round in which most of what was evicted returned, through a mapping or not. The little that a round
// evicts before stalls stop it may be hot data in front of cold, so it counts by the share of its target that it tested.
func (m *Meter) bounced(tested float64, mapped bool) {
	m.bounces, m.agreed = m.bounces+tested, m.agreed+tested
	m.mapped = m.mapped || mapped
	m.step = max(m.step/2, m.cfg.MinStep)
}

// progressed notes a round that took cold cache from the cgroup, of which a small share returned.
//
// If the cache shrank by no more than the new data that had piled up, and only back to about its smallest size so far,
// that says nothing about the rest. The multi-generational LRU before Linux 6.10 evicts new data in one round of three or
// so and data in use in the others, which then never bounce often enough in a row.
func (m *Meter) progressed(share float64, piled bool) {
	m.bounces = 0
	if !piled {
		m.agreed, m.mapped = 0, false
	}
	if share < m.cfg.Returned/5 {
		m.step, m.refill = min(m.step*2, m.cfg.MaxStep), min(m.refill*2, 1)
	}
	if m.digging {
		m.bounces = float64(m.cfg.Confirm - 1) // the next bounce means the same, so dig again without waiting for more
		m.agreed, m.refuted = m.bounces, true
	}
}

// next begins another round or ends the measurement.
func (m *Meter) next(s cgroup.Sample) {
	last := m.status.Rounds >= m.cfg.MaxRounds
	confirmed := m.bounces >= float64(m.cfg.Confirm) || m.agreed >= float64(m.cfg.Confirm) && m.asSmall(s)
	switch settled := confirmed && m.atRest(s) || s.Cache() < minCache; {
	case m.unfinished(s):
		m.unsettled(s)
	case settled && !last && m.untested(s):
		m.dig(s)
	case settled:
		m.finish(Settled, s)
	case last:
		m.unsettled(s)
	default:
		m.begin(s)
	}
}

// unfinished reports whether what this round has evicted is still on its way back after the longest wait, so that another
// round would do no better. For a small cache a horizon is enough if the measurement has already had that wait.
func (m *Meter) unfinished(s cgroup.Sample) bool {
	if s.Cache() < minCache {
		return m.refilling(s) && readBack(m.late, s) // if next to nothing came back late, tasks wait for something else
	}
	return m.tooLong(s) && m.returning(s) && (!m.digging || !m.overspent) // stalls can prevent a burst
}

// atRest reports whether the cache is about as large as before this round. The kernel can take far more than it is asked
// to. Data that is used less than once a horizon then takes some rounds to come back, and until it has, the cache is
// smaller than the need. Growth by new data does not count, as that may never end.
func (m *Meter) atRest(s cgroup.Sample) bool {
	grown := float64(s.Cache()) - float64(m.round.Cache())
	back := float64(s.Refaulted-m.round.Refaulted) - float64(s.Evicted-m.round.Evicted)
	return worthTesting(max(-grown, min(grown, back)), s) == 0
}

// unsettled ends a measurement whose last rounds do not agree, or that stalls got in the way of. What those rounds have
// taken may be in use and only slow to come back, so the need is the most that the cache held of late.
//
// But if the rounds had agreed on a result before a burst out of doubt, that stands, unless the burst has refuted it. Then
// it is still a high estimate.
func (m *Meter) unsettled(s cgroup.Sample) {
	m.finish(Unsettled, s)
	switch {
	case m.sure.Phase != Settled:
		m.status.Cache = max(m.status.Cache, m.uncut, slices.Max(m.held[max(0, len(m.held)-recentRounds):]))
	case m.refuted:
		m.status.Cache = max(m.status.Cache, m.sure.Cache)
	default:
		m.status.Phase, m.status.Cache, m.status.Slack, m.status.Burst = Settled, m.sure.Cache, m.sure.Slack, m.sure.Burst
	}
}

func (m *Meter) finish(p Phase, s cgroup.Sample) {
	m.status.Phase, m.status.Finished = p, s.Time
	room := m.room(s)
	m.status.Cache = m.counted(s) + room
	if p == Settled {
		waiting := max(m.waiting(s), worthTesting(arrived(m.mark, s), s), room) // nothing was evicted since the mark
		slack := Slack{Mapped: m.hidden(s), Room: room}
		// What waits may be the burst that the room is for. Neither that nor what is mapped counts twice.
		slack.New = min(waiting-room+m.queued, m.status.Cache-slack.Total())
		m.status.Slack = slack
		if slack.Mapped > 0 && !m.missed && front(s) > m.cfg.Burst {
			m.status.Burst = (front(s) + front(s)/4 + 1<<20 - 1) >> 20 << 20 // more than now, because use varies
		}
	}
}

// counted is the cache that counts as needed: what is there, and no less of what is not mapped than there was before
// the first burst.
func (m *Meter) counted(s cgroup.Sample) uint64 { return s.Cache() - front(s) + max(front(s), m.front) }

// room is what new data needs on top of the cache as it is. A burst that came between two rounds is gone by the end,
// and the next one has to fit. So the need is no less than what the last rounds held without their new data, and the
// most new data that any one horizon brought. Room is untested, like all new data, and counts as slack.
func (m *Meter) room(s cgroup.Sample) uint64 {
	if len(m.quiet) == 0 || m.most < max(minCache, hiddenShare*float64(s.Cache())) {
		return 0 // no round has ended, or what a limit has on top of the need is enough
	}
	base := slices.Min(m.quiet[max(0, len(m.quiet)-m.cfg.Confirm):])
	return uint64(max(0, base+m.most-float64(m.counted(s))))
}

// arrived is the new data, in bytes, that came into the cache from a to b, not counting what was read back.
func arrived(a, b cgroup.Sample) float64 {
	return max(0, float64(b.Cache())-float64(a.Cache())+float64(b.Evicted-a.Evicted)-float64(b.Refaulted-a.Refaulted))
}

// Group is the cgroup under measurement.
type Group interface {
	Read() (cgroup.Sample, error)
	Reclaim(bytes uint64) error
	// Poll adds what tasks have waited to the stall times of later samples. Called every cgroup.PollEvery, it reads that
	// often for one turn and then not at all for one, because each way shows waits that the other does not. With no
	// turn it reads now.
	Poll(turn time.Duration)
	// Survey makes later samples tell mapped files from shared memory. It may take seconds.
	Survey()
}

const (
	// turnsPerHorizon is how many turns at reading how long tasks wait, and at not reading it, a horizon has at least.
	// Waits are judged over a quarter of one, which so holds four of each.
	turnsPerHorizon = 32
	// shortestTurn is long against the time between two polls.
	shortestTurn = 4 * cgroup.PollEvery
	// longestTurn is 20 ticks of the slowest clock that kernels are built with. In that time a CPU counts if it has a
	// waiting task for a twentieth of it, which is the share that tasks may wait by default.
	longestTurn = 200 * time.Millisecond
)

// Turn is for how long Run has the waits of tasks read often, and then for how long not at all, given the horizon.
func Turn(horizon time.Duration) time.Duration {
	return min(max(horizon/turnsPerHorizon, shortestTurn), longestTurn)
}

// samplesPerHorizon is how many samples Run takes at least. The stall budget can stop a round only between two of them,
// and the round evicts for just a quarter of a horizon.
const samplesPerHorizon = 30

// Run measures g to the end. It samples it every tick, or more often if the horizon is short, and reports each step to
// progress, which may be nil. Once ctx is done, which progress may see to, it evicts nothing more.
func Run(ctx context.Context, g Group, cfg Config, tick time.Duration, progress func(cgroup.Sample, Status)) (Status, error) {
	m, turn := New(cfg), Turn(cfg.Horizon)
	tick = min(tick, max(cfg.Horizon/samplesPerHorizon, time.Millisecond))
	t, poll := time.NewTicker(tick), time.NewTicker(cgroup.PollEvery)
	defer t.Stop()
	defer poll.Stop()
	g.Poll(0) // what tasks waited before now is not for this measurement
	for {
		s, err := g.Read()
		if err == nil && m.waited(s) { // how much is mapped decides what comes next
			g.Survey()
			s, err = g.Read()
		}
		if err != nil {
			return m.Stop(), err
		}
		n := m.Step(s)
		if progress != nil {
			progress(s, m.Status())
		}
		if m.Status().Phase.Done() {
			return m.Status(), nil
		}
		if ctx.Err() != nil {
			return m.Stop(), context.Cause(ctx)
		}
		if n > 0 {
			if err := g.Reclaim(n); err != nil {
				return m.Stop(), err
			}
			if s, err = g.Read(); err != nil {
				return m.Stop(), err
			}
			m.Reclaimed(s)
		}
		for due := false; !due; {
			select {
			case <-ctx.Done():
				return m.Stop(), context.Cause(ctx)
			case <-poll.C:
				g.Poll(turn)
			case <-t.C:
				due = true
			}
		}
	}
}
