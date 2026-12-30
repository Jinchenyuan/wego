package scheduler_test

import (
	"testing"
	"time"

	"github.com/Jinchenyuan/wego/scheduler"
)

func TestStatus(t *testing.T) {
	for _, tc := range []struct {
		status                    scheduler.Status
		valid, cancel, reschedule bool
	}{
		{scheduler.StatusPending, true, true, true},
		{scheduler.StatusRunning, true, false, false},
		{scheduler.StatusSucceeded, true, false, false},
		{scheduler.StatusFailed, true, true, true},
		{scheduler.StatusCanceled, true, true, false},
		{"unknown", false, false, false},
	} {
		s := tc.status
		if s.Valid() != tc.valid || s.CanCancel() != tc.cancel || s.CanReschedule() != tc.reschedule {
			t.Error(s)
		}
	}
}

func TestClaimRequest(t *testing.T) {
	r := scheduler.ClaimRequest{Namespace: "orders", WorkerID: "worker", LeaseDuration: time.Minute, Limit: 8}
	check(t, r.Validate(), nil)
	r.Types = []string{"pay", "expire"}
	check(t, r.Validate(), nil)
	for _, change := range []func(*scheduler.ClaimRequest){
		func(r *scheduler.ClaimRequest) { r.Namespace = " " },
		func(r *scheduler.ClaimRequest) { r.WorkerID = "" },
		func(r *scheduler.ClaimRequest) { r.Types = []string{"pay", ""} },
		func(r *scheduler.ClaimRequest) { r.Types = []string{" expire"} },
		func(r *scheduler.ClaimRequest) { r.Limit = 0 },
		func(r *scheduler.ClaimRequest) { r.LeaseDuration = -1 },
	} {
		bad := r
		change(&bad)
		check(t, bad.Validate(), scheduler.ErrInvalidClaim)
	}
}
