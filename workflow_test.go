package tcgcsv

import (
	"os"
	"slices"
	"strings"
	"testing"
)

const workflowPath = ".github/workflows/tcgcsvd.yml"

func readWorkflow(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(workflowPath)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// The schedule would run on a fork too, so the job names its repository.
func TestWorkflowRunsOnlyHere(t *testing.T) {
	body := readWorkflow(t)
	found := false
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == "if: github.repository == 'mtgban/tcgcsv'" {
			found = true
		}
	}
	if !found {
		t.Errorf("%s does not guard the job on mtgban/tcgcsv", workflowPath)
	}
	if strings.Contains(body, "mtgban-website") {
		t.Errorf("%s still names mtgban-website", workflowPath)
	}
}

// Every schedule is one of the three dailies or the weekly products run.
func TestWorkflowCrons(t *testing.T) {
	var got []string
	for _, line := range strings.Split(readWorkflow(t), "\n") {
		line = strings.TrimSpace(line)
		if i := strings.Index(line, "cron:"); i >= 0 {
			expr := strings.TrimSpace(line[i+len("cron:"):])
			expr, _, _ = strings.Cut(expr, " #")
			got = append(got, strings.Trim(strings.TrimSpace(expr), `'"`))
		}
	}
	slices.Sort(got)
	want := []string{"15 18 * * 1", "15 21 * * *", "15 23 * * *", "15 3 * * *"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("crons = %q, want %q", got, want)
	}
}

// The pick step compares $SCHEDULE with the weekly cron's text, so the two must match.
func TestWorkflowProductsCron(t *testing.T) {
	body := readWorkflow(t)
	if !strings.Contains(body, "cron: '15 18 * * 1'") {
		t.Error("the weekly cron is not '15 18 * * 1'")
	}
	if n := strings.Count(body, "15 18 * * 1"); n != 2 {
		t.Errorf("15 18 * * 1 occurs %d times, want 2 (schedule and pick step)", n)
	}
}
