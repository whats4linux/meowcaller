package meowcaller

import (
	"testing"

	"go.mau.fi/whatsmeow/types"
)

// TestCallDetailsWithoutMedia is a call that never had media: everything answers, and
// says that there is nothing.
func TestCallDetailsWithoutMedia(t *testing.T) {
	c := &Call{id: "NO-MEDIA", peer: types.NewJID("2222", types.HiddenUserServer)}
	c.OnParticipantMute(func(types.JID, bool) { t.Error("a mute state nobody announced") })
	for _, level := range c.AudioLevels() {
		if level != 0 {
			t.Errorf("level %v without media", level)
		}
	}
	if stats := c.MediaStats(); stats != (MediaStats{}) {
		t.Errorf("stats without media: %+v", stats)
	}
}
