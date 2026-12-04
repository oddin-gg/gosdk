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

// closeWithSamplesQueued is what the actor does as it closes, once the machine knows: the
// samples it holds first, then the essential facts handled at the close (closing, the
// sessions' closures), each followed by a look at the lanes that have turned quiet, with
// the resume points published after each, as the actor publishes them.
func closeWithSamplesQueued(m *machine, facts []fact, closing []func()) {
	for _, f := range facts {
		m.sampleAtClose(f)
	}
	m.publishResumePoints()
	for _, fn := range closing {
		fn()
		m.publishResumePoints()
		m.quietLanesAtClose()
		m.publishResumePoints()
	}
}

// foreignMarker is what the actor does with a snapshot_complete of a request another
// client asked for.
func foreignMarker(m *machine, id uuid.UUID, taken Stamp) { m.foreignMarker(id, taken) }
