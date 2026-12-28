package sip

import (
	"testing"

	"github.com/sirupsen/logrus"

	"siprec-server/pkg/siprec"
)

func TestActiveCallRemovedAfterSessionChange(t *testing.T) {
	for name, session := range map[string]*siprec.RecordingSession{
		"no recording session": nil,
		"recording session":    {ID: "session-1"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &CustomSIPServer{logger: logrus.New(), handler: &Handler{ActiveCalls: NewShardedMap(16)}}
			call := &CallState{CallID: "call-1", RecordingSession: session}

			s.syncCallToActiveList("call-1", call)
			if n := s.handler.GetActiveCallCount(); n != 1 {
				t.Fatalf("active calls after sync = %d, want 1", n)
			}

			// A re-INVITE can replace the recording session mid-call.
			call.RecordingSession = &siprec.RecordingSession{ID: "session-2"}
			s.removeCallFromActiveList("call-1", call)
			if n := s.handler.GetActiveCallCount(); n != 0 {
				t.Fatalf("active calls after removal = %d, want 0", n)
			}
		})
	}
}
