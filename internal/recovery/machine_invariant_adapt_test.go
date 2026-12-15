package recovery

import "github.com/google/uuid"

// What the randomized invariant test reads of the machine's state.

// laneGenuine reports whether the lane's late start was proved by a delivery that waited
// longer than the limit with no replay traffic to explain it.
func laneGenuine(l *lane) bool { return l.genuine }

// sessionStateSize counts the entries a session and its lanes keep that could grow.
func sessionStateSize(s *session) int {
	n := len(s.replayed.episodes) + len(s.replayed.marks)
	for _, l := range s.lanes {
		n += len(l.held) + len(l.jumps) + len(l.lateAsked)
		if l.gap != nil {
			n += len(l.gap.asked)
		}
	}
	return n
}

// closingFact is an essential fact handled as the actor closes: the closure of a session.
type closingFact struct {
	session uuid.UUID
	fn      func()
}

// closeWithSamplesQueued is what the actor does as it closes, once the machine knows: the
// samples it holds first, then the essential facts handled at the close (closing, the
// sessions' closures), each followed by a look at the lanes that have turned quiet, with
// the resume points published after each, as the actor publishes them. A sample that met a
// stale clock offset is read again after each fact: a closure judges the ones of its session first, and what is left
// is judged at the end.
func closeWithSamplesQueued(m *machine, facts []fact, closing []closingFact) {
	var stale []fact
	for _, f := range facts {
		if stale1, _ := m.sampleAtClose(f); stale1 {
			stale = append(stale, f)
		}
	}
	m.publishResumePoints()
	for _, c := range closing {
		var rest []fact
		for _, f := range stale {
			var id uuid.UUID
			switch f := f.(type) {
			case factProcessed:
				id = f.session
			case factSessionAlive:
				id = f.session
			}
			if id != c.session {
				rest = append(rest, f)
				continue
			}
			m.sampleBeforeClosure(f)
		}
		stale = rest
		m.publishResumePoints()
		c.fn()
		// the samples that still met a stale clock offset are read again, as the actor does
		again := stale
		stale = nil
		for _, f := range again {
			if stale1, _ := m.sampleAtClose(f); stale1 {
				stale = append(stale, f)
			}
		}
		m.publishResumePoints()
		m.quietLanesAtClose()
		m.publishResumePoints()
	}
	for _, f := range stale {
		m.sampleBeforeClosure(f)
	}
	m.publishResumePoints()
}

// foreignMarker is what the actor does with a snapshot_complete of a request another
// client asked for.
func foreignMarker(m *machine, id uuid.UUID, taken Stamp) { m.foreignMarker(id, taken) }
