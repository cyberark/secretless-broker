package configfile

import (
	"context"
	"log"
	"time"

	"github.com/fsnotify/fsnotify"
)

var logFatal = log.Fatal

// AttachWatcher watches filename and calls runner on each change event.
// It runs until ctx is cancelled; the returned channel closes when the
// watcher goroutine exits.
func AttachWatcher(ctx context.Context, filename string, runner func()) <-chan struct{} {
	done := make(chan struct{})

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		logFatal(err)
		close(done)
		return done
	}

	go func() {
		defer close(done)
		defer watcher.Close()

		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				if event.Op&fsnotify.Write == fsnotify.Write {
					log.Printf("WARN: Watched file '%s' modified!", filename)
					go runner()
				} else if event.Op&fsnotify.Remove == fsnotify.Remove ||
					event.Op&fsnotify.Rename == fsnotify.Rename {
					log.Printf("WARN: Watched file '%s' has been removed!",
						filename)

					// Some editors remove the old file and replace it with a new one.
					// Wait briefly before trying to reattach; honour context cancellation
					// so the goroutine exits promptly during shutdown or tests.
					select {
					case <-ctx.Done():
						return
					case <-time.After(1 * time.Second):
					}

					log.Printf("WARN: Trying to reattach to '%s'...", filename)
					AttachWatcher(ctx, filename, runner) // done channel intentionally discarded

					// If the file disappeared, we know it changed so run the trigger
					go runner()
				}
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				log.Println("error:", err)
			}
		}
	}()

	log.Printf("Attaching filesystem notifier onto %s", filename)
	err = watcher.Add(filename)
	if err != nil {
		logFatal(err)
		watcher.Close()
	}

	return done
}
