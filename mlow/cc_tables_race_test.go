package mlow

import (
	"os"
	"os/exec"
	"sync"
	"testing"
)

// TestLoadCcTablesFromTwoGoroutines loads the tables the way a call does: the
// microphone's encoder and the peer's decoder may both be first. It runs in a
// process of its own, where no other test has loaded them. Run it with -race.
func TestLoadCcTablesFromTwoGoroutines(t *testing.T) {
	if os.Getenv("MLOW_FRESH_TABLES") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLoadCcTablesFromTwoGoroutines$")
		cmd.Env = append(os.Environ(), "MLOW_FRESH_TABLES=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	var got [2]*CcTables
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range got {
		wg.Go(func() {
			<-start
			got[i] = LoadCcTables()
		})
	}
	close(start)
	wg.Wait()
	if got[0] == nil || got[0] != got[1] {
		t.Fatalf("two table sets: %p and %p", got[0], got[1])
	}
}
