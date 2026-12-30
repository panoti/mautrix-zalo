package msgconv

import (
	"testing"

	"github.com/panoti/zca-go/model"
)

func TestReactions(t *testing.T) {
	seen := map[model.ReactionIcon]bool{}
	for _, icon := range reactions {
		if icon.Type() < 0 || seen[icon] {
			t.Errorf("%q is unknown to Zalo or twice in the list", icon)
		}
		seen[icon] = true
		emoji := ReactionToMatrix(string(icon))
		if emoji == string(icon) {
			t.Errorf("%q has no emoji", icon)
		}
		if _, ok := ReactionToZalo(emoji); !ok {
			t.Errorf("%s has no way back", emoji)
		}
	}
	if len(seen) != 54 {
		t.Errorf("%d reactions, want all 54", len(seen))
	}
	for emoji, want := range map[string]model.ReactionIcon{
		"❤": model.ReactionHeart, "❤️": model.ReactionHeart, "👍🏽": model.ReactionLike, "👍": model.ReactionLike, "👎": model.ReactionDislike,
		"😢": model.ReactionVerySad, "🙏🏻": model.ReactionPray, "😍": model.ReactionHeart,
	} {
		if got, ok := ReactionToZalo(emoji); !ok || got != want {
			t.Errorf("%s becomes %q, want %q", emoji, got, want)
		}
	}
	// Zalo has pictures of a knife and of a hammer. They must not stand for something nice.
	for _, emoji := range []string{"🦖", "🎂", "🎉", "🤔"} {
		if icon, ok := ReactionToZalo(emoji); ok {
			t.Errorf("%s became %q", emoji, icon)
		}
	}
	if got := ReactionToMatrix("🦖"); got != "🦖" {
		t.Errorf("an unknown reaction became %q", got)
	}
	if n := len(Reactions()); n < 45 {
		t.Errorf("only %d reactions can be used", n)
	}
}
