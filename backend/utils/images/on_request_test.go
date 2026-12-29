package images

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestUploadsWaitForBackgroundProcessing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		previousUpload, previousProcessing := uploadSlot, processingSlot
		uploadSlot, processingSlot = make(chan struct{}, 1), make(chan struct{}, 1)
		defer func() { uploadSlot, processingSlot = previousUpload, previousProcessing }()

		release, err := acquireBackgroundProcessing(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := acquireBackgroundProcessing(t.Context()); !errors.Is(err, ErrProcessingBusy) {
			t.Fatalf("second background job = %v", err)
		}
		canceled, cancel := context.WithCancel(t.Context())
		result := make(chan error, 2)
		go func() {
			_, _, err := AcquireProcessing(canceled)
			result <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled upload = %v", err)
		}

		var releaseUpload func()
		go func() {
			var err error
			_, releaseUpload, err = AcquireProcessing(t.Context())
			result <- err
		}()
		synctest.Wait()
		select {
		case err := <-result:
			t.Fatalf("upload did not wait: %v", err)
		default:
		}
		release()
		if err := <-result; err != nil {
			t.Fatal(err)
		}
		// Uploads still turn each other away.
		if _, _, err := AcquireProcessing(t.Context()); !errors.Is(err, ErrProcessingBusy) {
			t.Fatalf("concurrent upload = %v", err)
		}
		if _, err := acquireBackgroundProcessing(t.Context()); !errors.Is(err, ErrProcessingBusy) {
			t.Fatalf("background job during an upload = %v", err)
		}
		releaseUpload()
	})
}
