package strategy

import "testing"

func TestSchedulerGetHandleFuncTrimsConfiguredTaskNames(t *testing.T) {
	s := NewScheduler(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	for _, task := range []string{"manual_event_replay", "fb_poly_leg_repair"} {
		if got := s.getHandleFunc(" less_one ", " "+task+" "); got == nil {
			t.Fatalf("task %q was not recognized after trimming", task)
		}
	}
}
