package configfile

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestAttachWatcher(t *testing.T) {
	t.Run("AttachWatcher", func(t *testing.T) {
		// fatalErrCh receives errors forwarded by the logFatal mock.
		// Buffered so the sender (watcher goroutine) never blocks.
		fatalErrCh := make(chan error, 1)

		// Save and restore the package-level logFatal so this test cannot
		// pollute other tests in the package.  Registered first so it runs
		// last (t.Cleanup is LIFO), after the context cancel + done-wait
		// below have guaranteed the goroutine has exited.
		origLogFatal := logFatal
		t.Cleanup(func() { logFatal = origLogFatal })

		logFatal = func(v ...interface{}) {
			fatalErrCh <- v[0].(error)
		}

		// ctx drives the watcher goroutine lifetime.  Cancel it (and wait for
		// the goroutine to exit) before restoring logFatal so there is no
		// window in which the goroutine could call the real log.Fatal.
		ctx, cancel := context.WithCancel(context.Background())

		// changeCh receives a signal each time the watcher fires onChange.
		// Buffered so the sender (watcher goroutine) never blocks.
		changeCh := make(chan struct{}, 10)
		onChange := func() { changeCh <- struct{}{} }

		// checkChangeCount blocks until count new change events have been
		// received or the per-call deadline expires.  The channel receive
		// provides the happens-before guarantee that replaced the old
		// time.Sleep heuristic.  The deadline is 2 s to accommodate the
		// 1-second sleep in AttachWatcher before it retries after a file
		// removal (fs_watcher.go).
		checkChangeCount := func(t *testing.T, count int) {
			t.Helper()
			deadline := time.Now().Add(2 * time.Second)
			for i := 0; i < count; i++ {
				select {
				case <-changeCh:
				case <-time.After(time.Until(deadline)):
					t.Errorf("timed out: got %d change events, want %d", i, count)
					return
				}
			}
		}

		// assertNoFatalErr verifies that no logFatal call has occurred.
		assertNoFatalErr := func(t *testing.T) {
			t.Helper()
			select {
			case err := <-fatalErrCh:
				t.Errorf("unexpected fatal error: %v", err)
			default:
			}
		}

		// Create a temp file to watch
		tempDir, _ := os.MkdirTemp("", "configfile_watcher")
		defer os.RemoveAll(tempDir)
		file, err := os.CreateTemp(tempDir, "configfile")
		assert.NoError(t, err)

		done := AttachWatcher(ctx, file.Name(), onChange)
		t.Cleanup(func() {
			cancel()
			<-done // wait for the goroutine to exit before logFatal is restored
		})
		checkChangeCount(t, 0)
		assertNoFatalErr(t)

		// Write to the file and check that the listener is called
		_, err = file.WriteString("test")
		assert.NoError(t, err)
		checkChangeCount(t, 1)
		assertNoFatalErr(t)

		_, err = file.WriteString("test again")
		file.Close()
		assert.NoError(t, err)
		checkChangeCount(t, 1)
		assertNoFatalErr(t)

		// Delete the file and check that the listener is called and an error
		// occurs.  The watcher sleeps 1 s before trying to reattach, so we
		// allow 2 s before declaring a timeout.
		err = os.Remove(file.Name())
		assert.NoError(t, err)
		checkChangeCount(t, 1)
		select {
		case fatalErr := <-fatalErrCh:
			assert.Error(t, fatalErr)
		case <-time.After(2 * time.Second):
			t.Error("timed out waiting for fatal error from logFatal")
		}
	})
}
