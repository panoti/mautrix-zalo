package msgconv

import (
	"testing"

	"github.com/panoti/zca-go/model"
)

func TestReactions(t *testing.T) {
	seen := map[model.ReactionIcon]bool{}
	for _, r := range reactions {
		if r.icon.Type() < 0 || seen[r.icon] {
			t.Errorf("%q is unknown to Zalo or twice in the list", r.icon)
		}
		seen[r.icon] = true
		if got := ReactionToMatrix(string(r.icon)); got != r.emoji {
			t.Errorf("%q becomes %s, want %s", r.icon, got, r.emoji)
		}
		if _, ok := ReactionToZalo(r.emoji); !ok {
			t.Errorf("%s has no way back", r.emoji)
		}
	}
	if len(seen) != 54 {
		t.Errorf("%d reactions, want all 54", len(seen))
	}
	for emoji, want := range map[string]model.ReactionIcon{
		"❤": model.ReactionHeart, "❤️": model.ReactionHeart, "👍🏽": model.ReactionLike, "👍": model.ReactionLike, "👎": model.ReactionDislike,
		"😢": model.ReactionVerySad, "🙏🏻": model.ReactionThanks,
	} {
		if got, ok := ReactionToZalo(emoji); !ok || got != want {
			t.Errorf("%s becomes %q, want %q", emoji, got, want)
		}
	}
	if icon, ok := ReactionToZalo("🦖"); ok {
		t.Errorf("a dinosaur became %q", icon)
	}
	if got := ReactionToMatrix("🦖"); got != "🦖" {
		t.Errorf("an unknown reaction became %q", got)
	}
	if n := len(Reactions()); n < 45 {
		t.Errorf("only %d reactions can be used", n)
	}
}
