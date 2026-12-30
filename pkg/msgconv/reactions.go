package msgconv

import (
	"strings"

	"github.com/panoti/zca-go/model"
)

// reactions are the pictures of Zalo's reactions as emoji. If two are alike, the first one is what an emoji becomes.
var reactions = []struct {
	icon  model.ReactionIcon
	emoji string
}{
	{model.ReactionHeart, "❤️"}, {model.ReactionLike, "👍️"}, {model.ReactionHaha, "😆"}, {model.ReactionWow, "😮"},
	{model.ReactionCry, "😭"}, {model.ReactionAngry, "😡"}, {model.ReactionKiss, "😘"}, {model.ReactionTearsOfJoy, "😂"},
	{model.ReactionShit, "💩"}, {model.ReactionRose, "🌹"}, {model.ReactionBrokenHeart, "💔"}, {model.ReactionDislike, "👎️"},
	{model.ReactionLove, "😍"}, {model.ReactionConfused, "😕"}, {model.ReactionWink, "😉"}, {model.ReactionFade, "🥀"},
	{model.ReactionSun, "☀️"}, {model.ReactionBirthday, "🎂"}, {model.ReactionBomb, "💣️"}, {model.ReactionOK, "👌"},
	{model.ReactionPeace, "✌️"}, {model.ReactionThanks, "🙏"}, {model.ReactionPunch, "👊"}, {model.ReactionShare, "🤝"},
	{model.ReactionPray, "🙇"}, {model.ReactionNo, "🙅"}, {model.ReactionBad, "👎️"}, {model.ReactionLoveYou, "🤟"},
	{model.ReactionSad, "😞"}, {model.ReactionVerySad, "😢"}, {model.ReactionCool, "😏"}, {model.ReactionNerd, "🤓"},
	{model.ReactionBigSmile, "😁"}, {model.ReactionSunglasses, "😎"}, {model.ReactionNeutral, "😐️"}, {model.ReactionSadFace, "😔"},
	{model.ReactionBye, "👋"}, {model.ReactionSleepy, "😴"}, {model.ReactionWipe, "😅"}, {model.ReactionDig, "🤔"},
	{model.ReactionAnguish, "😧"}, {model.ReactionHandclap, "👏"}, {model.ReactionAngryFace, "😠"}, {model.ReactionFChair, "😳"},
	{model.ReactionLChair, "🙄"}, {model.ReactionRChair, "😒"}, {model.ReactionSilent, "🤐"}, {model.ReactionSurprise, "😲"},
	{model.ReactionEmbarrassed, "😖"}, {model.ReactionAfraid, "😨"}, {model.ReactionSad2, "🙁"}, {model.ReactionBigLaugh, "🤣"},
	{model.ReactionRich, "🤑"}, {model.ReactionBeer, "🍻"},
}

// more emoji that mean one of Zalo's.
var alike = map[string]model.ReactionIcon{
	"♥": model.ReactionHeart, "💖": model.ReactionHeart, "💕": model.ReactionHeart, "🧡": model.ReactionHeart,
	"💛": model.ReactionHeart, "💚": model.ReactionHeart, "💙": model.ReactionHeart, "💜": model.ReactionHeart,
	"😄": model.ReactionHaha, "😃": model.ReactionBigSmile, "😀": model.ReactionBigSmile, "😯": model.ReactionWow,
	"😥": model.ReactionVerySad, "☹": model.ReactionSad2, "🥰": model.ReactionLove, "🍺": model.ReactionBeer, "🎉": model.ReactionBirthday,
}

var (
	emojiOf = map[model.ReactionIcon]string{}
	iconOf  = map[string]model.ReactionIcon{}
)

func init() {
	for _, r := range reactions {
		emojiOf[r.icon] = r.emoji
		if _, taken := iconOf[plainEmoji(r.emoji)]; !taken {
			iconOf[plainEmoji(r.emoji)] = r.icon
		}
	}
	for emoji, icon := range alike {
		iconOf[emoji] = icon
	}
}

// plainEmoji drops what apps add in different ways: the mark for a coloured picture and the colour of the skin.
func plainEmoji(emoji string) string {
	return strings.Map(func(r rune) rune {
		if r == 0xFE0F || r >= 0x1F3FB && r <= 0x1F3FF {
			return -1
		}
		return r
	}, emoji)
}

// ReactionToMatrix returns the emoji for a reaction of Zalo. One that isn't known stays as Zalo writes it.
func ReactionToMatrix(icon string) string {
	if emoji, ok := emojiOf[model.ReactionIcon(icon)]; ok {
		return emoji
	}
	return icon
}

// ReactionToZalo returns the reaction for an emoji. ok is false if Zalo has none like it.
func ReactionToZalo(emoji string) (icon model.ReactionIcon, ok bool) {
	icon, ok = iconOf[plainEmoji(emoji)]
	return icon, ok
}

// Reactions are the emoji that can be used.
func Reactions() []string {
	all := make([]string, 0, len(reactions))
	for _, r := range reactions {
		if iconOf[plainEmoji(r.emoji)] == r.icon {
			all = append(all, r.emoji)
		}
	}
	return all
}
