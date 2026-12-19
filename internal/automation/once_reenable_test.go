package automation

import (
	"testing"
	"time"
)

// TestReEnablePastOncePreservesAt pins REVIEW_FINDINGS #9b: re-enabling a
// one-time automation whose At is already in the past must store the original
// At instant (so the normal catch-up policy applies to it), NOT a zero
// next_run_at (which would look extremely overdue and record a missed run with
// a zero PlannedAt). Both SetEnabled and Update must follow this rule.
func TestReEnablePastOncePreservesAt(t *testing.T) {
	cases := []struct {
		name   string
		enable func(st *Store, a Automation) error
	}{
		{
			name: "SetEnabled",
			enable: func(st *Store, a Automation) error {
				return st.SetEnabled(a.ID, true)
			},
		},
		{
			name: "Update",
			enable: func(st *Store, a Automation) error {
				updated := a
				updated.Enabled = true
				return st.Update(&updated)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, cursor := newTestStore(t)
			at := cursor.t.Add(-2 * time.Hour) // in the past relative to the store clock
			a := Automation{
				Title: "once", Prompt: "p", WorkingDir: "/x",
				Schedule: Schedule{Kind: KindOnce, At: at.Format(time.RFC3339), Timezone: "UTC"},
				Enabled:  true,
			}
			if err := st.Create(&a); err != nil {
				t.Fatalf("Create: %v", err)
			}
			if err := st.SetEnabled(a.ID, false); err != nil {
				t.Fatalf("disable: %v", err)
			}
			// Re-fetch: Update needs the current stored row (with Enabled=false).
			cur, ok := st.Get(a.ID)
			if !ok {
				t.Fatal("automation missing after disable")
			}
			if err := tc.enable(st, cur); err != nil {
				t.Fatalf("re-enable: %v", err)
			}
			got, ok := st.Get(a.ID)
			if !ok {
				t.Fatal("automation missing after re-enable")
			}
			if got.NextRunAt == nil {
				t.Fatal("re-enabled past once automation has nil next_run_at")
			}
			if got.NextRunAt.IsZero() {
				t.Fatal("re-enabled past once automation stored a ZERO next_run_at (REVIEW_FINDINGS #9b)")
			}
			if !got.NextRunAt.Equal(at) {
				t.Fatalf("NextRunAt = %v, want the stored At %v", *got.NextRunAt, at)
			}
		})
	}
}
