package docker

import (
	"testing"
	"time"
)

func TestImageFresh(t *testing.T) {
	now := time.Now()
	hour := time.Hour

	// Nothing known: pull.
	if imageFresh("fresh-a", time.Time{}, now, hour) {
		t.Fatal("an image with no pull or tag time must be pulled")
	}
	// After a Wings restart the engine's tag time decides.
	if !imageFresh("fresh-b", now.Add(-10*time.Minute), now, hour) {
		t.Fatal("an image tagged 10 minutes ago is fresh")
	}
	if imageFresh("fresh-c", now.Add(-2*hour), now, hour) {
		t.Fatal("an image tagged 2 hours ago must be pulled again")
	}
	// A pull by this process wins over the tag time.
	imagePulledAt.Store("fresh-d", now.Add(-2*hour))
	if imageFresh("fresh-d", now, now, hour) {
		t.Fatal("this process's last pull decides when it exists")
	}
}
