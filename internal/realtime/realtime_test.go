package realtime

import (
	"slices"
	"testing"
)

func TestOriginHostsComeFromTheCORSList(t *testing.T) {
	got := originHosts([]string{"https://vera.app", "http://localhost:3000", "not a url", ""})
	if !slices.Equal(got, []string{"vera.app", "localhost:3000"}) {
		t.Fatalf("got %v", got)
	}
}

func TestTopicsSplitIntoKindAndID(t *testing.T) {
	for topic, want := range map[string]bool{"event:abc": true, "event:": false, ":abc": false, "event": false} {
		if _, _, ok := splitTopic(topic); ok != want {
			t.Errorf("%q: ok=%v", topic, ok)
		}
	}
}
