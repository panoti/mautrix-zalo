package connector

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/panoti/zca-go/model"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/appservice"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/networkid"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

const (
	// maxSets is how many sets are shown. Apps put all of them in one list.
	maxSets = 60
	// maxInSet keeps a set below the size that Matrix allows for an event. Zalo's largest has 50.
	maxInSet = 120
	// storeAge is how long the list of the store is kept.
	storeAge = 24 * time.Hour
	// setPause is between two sets that Zalo is asked for.
	setPause = time.Second
	// atOnce is how many pictures of a set are copied at the same time.
	atOnce = 4

	stickerNetwork = "zalo"
	packPrefix     = "zalo."
)

// StickerMetadata is where the sets of stickers are in Matrix.
type StickerMetadata struct {
	// Space is the room that has them.
	Space id.RoomID `json:"space,omitempty"`
	// Sets has the set at each position, or noSet.
	Sets []int `json:"sets,omitempty"`
	// Extra are sets that are only wanted in Matrix.
	Extra []int `json:"extra,omitempty"`
}

// noSet marks a position without a set. Zalo has a set with the number 0.
const noSet = -1

// stickerSets copies the owner's sets of stickers to Matrix, one run at a time.
type stickerSets struct {
	mu      sync.Mutex
	running bool
	again   bool
	after   []func(error)

	storeMu sync.Mutex
	store   []model.StickerCategoryInfo
	stored  time.Time
	retired map[int]string // names of sets that are not in the store
}

// refreshStickers starts a run in the background. If there is one already, another one follows. after, which can be nil,
// is called when the sets are up to date or that has failed.
func (c *ZaloClient) refreshStickers(after func(error)) {
	c.sets.mu.Lock()
	defer c.sets.mu.Unlock()
	if after != nil {
		c.sets.after = append(c.sets.after, after)
	}
	c.sets.again = true
	if c.sets.running {
		return
	}
	c.sets.running = true
	go func() {
		ctx, cancel := context.WithTimeout(c.login.Log.WithContext(c.connector.Bridge.BackgroundCtx), 2*time.Hour)
		defer cancel()
		for {
			c.sets.mu.Lock()
			if !c.sets.again {
				c.sets.running = false
				c.sets.mu.Unlock()
				return
			}
			after := c.sets.after
			c.sets.again, c.sets.after = false, nil
			c.sets.mu.Unlock()
			err := c.syncStickers(ctx)
			if err != nil {
				c.login.Log.Err(err).Msg("Failed to bring all sets of stickers over")
			}
			for _, each := range after {
				each(err)
			}
		}
	}()
}

func (c *ZaloClient) stickerMetadata() StickerMetadata {
	c.mu.Lock()
	defer c.mu.Unlock()
	meta := c.metadata().Stickers
	meta.Sets, meta.Extra = slices.Clone(meta.Sets), slices.Clone(meta.Extra)
	return meta
}

// wantedSets returns the installed sets, then those that are only wanted here.
func (c *ZaloClient) wantedSets(ctx context.Context, account Account) (installed, all []int, err error) {
	answer, err := account.GetInstalledStickers(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, set := range answer.CategoryIDs {
		if !slices.Contains(installed, int(set)) {
			installed = append(installed, int(set))
		}
	}
	all = slices.Clone(installed)
	for _, set := range c.stickerMetadata().Extra {
		if !slices.Contains(all, set) {
			all = append(all, set)
		}
	}
	return installed, all, nil
}

// syncStickers makes the packs in the space the same as the sets in Zalo. A pack that only moves keeps its pictures.
func (c *ZaloClient) syncStickers(ctx context.Context) error {
	account, err := c.connected()
	if err != nil {
		return err
	}
	_, wanted, err := c.wantedSets(ctx, account)
	if err != nil {
		return err
	}
	wanted = wanted[:min(len(wanted), maxSets)]
	space, err := c.login.GetSpaceRoom(ctx)
	if err != nil {
		return err
	}
	if space == "" {
		return errors.New("the stickers need a space: bridge.personal_filtering_spaces is off")
	}
	meta := c.stickerMetadata()
	if meta.Space != space {
		meta.Space, meta.Sets = space, nil
	}
	now, moves := plan(meta.Sets, wanted)
	if err := c.movePacks(ctx, space, meta.Sets, now, moves); err != nil {
		return err
	}
	if err := c.showPacks(ctx, space, len(wanted)); err != nil {
		return fmt.Errorf("failed to add the stickers to the account: %w", err)
	}
	var problems []error
	copied := 0
	for position, set := range wanted {
		if now[position] == set {
			continue
		}
		pack, err := c.buildPack(ctx, account, set)
		if err == nil {
			err = c.writePack(ctx, space, position, pack)
		}
		if err != nil {
			problems = append(problems, fmt.Errorf("set %d: %w", set, err))
			if ctx.Err() != nil {
				break
			}
		} else {
			now[position] = set
			copied++
			c.saveSets(space, now)
		}
		time.Sleep(setPause)
	}
	c.login.Log.Info().Int("sets", len(wanted)).Int("copied", copied).Int("failed", len(problems)).Msg("The sets of stickers are up to date")
	return errors.Join(problems...)
}

// plan says what is at each position once the packs that are there have moved, and which positions change. New sets are
// not there yet, their positions are empty.
func plan(have, wanted []int) (now, changed []int) {
	now = make([]int, max(len(have), len(wanted)))
	for position := range now {
		now[position] = noSet
		if position < len(wanted) && slices.Contains(have, wanted[position]) {
			now[position] = wanted[position]
		}
		before := noSet
		if position < len(have) {
			before = have[position]
		}
		if before != now[position] {
			changed = append(changed, position)
		}
	}
	return now, changed
}

// movePacks puts the packs that are there in their new order. now gets noSet where that fails.
func (c *ZaloClient) movePacks(ctx context.Context, space id.RoomID, have, now, changed []int) error {
	if len(changed) == 0 {
		return nil
	}
	packs := map[int]*event.ImagePackEventContent{}
	for _, position := range changed {
		if set := now[position]; set != noSet {
			pack, err := c.readPack(ctx, space, slices.Index(have, set))
			if err != nil {
				c.login.Log.Err(err).Int("set", set).Msg("Failed to read a pack, copying it again")
				now[position] = noSet
				continue
			}
			packs[position] = pack
		}
	}
	// If the bridge stops in the middle of this, what is about to change is copied again.
	uncertain := slices.Clone(now)
	for _, position := range changed {
		uncertain[position] = noSet
	}
	c.saveSets(space, uncertain)
	for _, position := range changed {
		pack := packs[position]
		if pack == nil {
			pack = &event.ImagePackEventContent{Images: map[string]*event.ImagePackImage{}}
		}
		if err := c.writePack(ctx, space, position, pack); err != nil {
			return err
		}
	}
	c.saveSets(space, now)
	return nil
}

func (c *ZaloClient) saveSets(space id.RoomID, sets []int) {
	end := len(sets)
	for end > 0 && sets[end-1] == noSet {
		end--
	}
	c.changeMetadata(func(meta *UserLoginMetadata) {
		meta.Stickers.Space, meta.Stickers.Sets = space, slices.Clone(sets[:end])
	})
}

// packKey names a pack. Apps show the packs in the order of these names.
func packKey(position int) string { return fmt.Sprintf("%s%03d", packPrefix, position) }

func (c *ZaloClient) readPack(ctx context.Context, space id.RoomID, position int) (*event.ImagePackEventContent, error) {
	matrix, ok := c.connector.Bridge.Matrix.(bridgev2.MatrixConnectorWithArbitraryRoomState)
	if !ok {
		return nil, errors.New("the bridge can't read rooms")
	}
	e, err := matrix.GetStateEvent(ctx, space, event.StateUnstableImagePack, packKey(position))
	if err != nil {
		return nil, err
	}
	pack, ok := e.Content.Parsed.(*event.ImagePackEventContent)
	if !ok || len(pack.Images) == 0 {
		return nil, errors.New("there is no pack")
	}
	return pack, nil
}

func (c *ZaloClient) writePack(ctx context.Context, space id.RoomID, position int, pack *event.ImagePackEventContent) error {
	_, err := c.connector.Bridge.Bot.SendState(ctx, space, event.StateUnstableImagePack, packKey(position), &event.Content{Parsed: pack}, time.Now())
	return err
}

// buildPack copies a set.
func (c *ZaloClient) buildPack(ctx context.Context, account Account, set int) (*event.ImagePackEventContent, error) {
	info, err := account.GetStickerCategoryInfo(ctx, set)
	if err != nil && set != 0 {
		return nil, err
	}
	if set == 0 {
		info.Name = cmp.Or(strings.TrimSpace(info.Name), builtInName)
	}
	list, err := account.GetStickerCategoryDetail(ctx, set)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errors.New("Zalo gave no stickers")
	}
	list = list[:min(len(list), maxInSet)]
	contents := make([]*event.MessageEventContent, len(list))
	to := room{intent: c.connector.Bridge.Bot} // no room: these are not encrypted
	var problem error
	for range 2 { // a second time for those that failed
		var group sync.WaitGroup
		var mu sync.Mutex
		slots := make(chan struct{}, atOnce)
		for i, sticker := range list {
			if contents[i] != nil {
				continue
			}
			if sticker.CateID == 0 {
				sticker.CateID = model.Int(set)
			}
			slots <- struct{}{}
			group.Go(func() {
				defer func() { <-slots }()
				content, err := c.stickerContent(ctx, to, sticker)
				mu.Lock()
				defer mu.Unlock()
				if contents[i] = content; err != nil {
					problem = err
				}
			})
		}
		group.Wait()
		if !slices.Contains(contents, nil) {
			break
		}
	}
	pack := &event.ImagePackEventContent{
		Images: map[string]*event.ImagePackImage{},
		Metadata: event.ImagePackMetadata{
			DisplayName: cmp.Or(strings.TrimSpace(info.Name), fmt.Sprintf("Zalo %d", set)), Usage: []event.ImagePackUsage{event.ImagePackUsageSticker},
		},
	}
	for i, content := range contents {
		if content != nil {
			pack.Images[fmt.Sprintf("zalo_%d_%03d", set, i)] = &event.ImagePackImage{URL: content.URL, Body: content.Body, Info: content.Info}
		}
	}
	// One broken picture is no reason to go without the set, but most of them failing is one to try again later.
	if len(pack.Images)*2 < len(list) {
		return nil, fmt.Errorf("%d of %d stickers failed: %w", len(list)-len(pack.Images), len(list), problem)
	}
	return pack, nil
}

// showPacks makes the packs part of the owner's account, so that apps offer them in every room.
func (c *ZaloClient) showPacks(ctx context.Context, space id.RoomID, count int) error {
	puppet, ok := c.login.User.DoublePuppet(ctx).(interface{ Matrix() *appservice.IntentAPI })
	if !ok {
		return errors.New("double puppeting is not set up")
	}
	account := puppet.Matrix()
	var data map[string]json.RawMessage
	err := account.GetAccountData(ctx, event.AccountDataUnstableImagePackRooms.Type, &data)
	if err != nil && !errors.Is(err, mautrix.MNotFound) {
		return err
	}
	changed, err := withPacks(data, space, count)
	if err != nil || changed == nil {
		return err
	}
	return account.SetAccountData(ctx, event.AccountDataUnstableImagePackRooms.Type, changed)
}

// withPacks adds the packs to the list of an account and keeps everything else in it. It returns nil if nothing changes.
func withPacks(data map[string]json.RawMessage, space id.RoomID, count int) (map[string]json.RawMessage, error) {
	rooms := map[id.RoomID]map[string]json.RawMessage{}
	if len(data["rooms"]) > 0 {
		if err := json.Unmarshal(data["rooms"], &rooms); err != nil {
			return nil, fmt.Errorf("the account's list of stickers is not as expected: %w", err)
		}
	}
	packs := map[string]json.RawMessage{}
	for key, value := range rooms[space] {
		if !strings.HasPrefix(key, packPrefix) {
			packs[key] = value
		}
	}
	for position := range count {
		packs[packKey(position)] = json.RawMessage("{}")
	}
	if slices.Equal(slices.Sorted(maps.Keys(packs)), slices.Sorted(maps.Keys(rooms[space]))) {
		return nil, nil
	}
	if rooms == nil { // "rooms": null
		rooms = map[id.RoomID]map[string]json.RawMessage{}
	}
	rooms[space] = packs
	list, err := json.Marshal(rooms)
	if err != nil {
		return nil, err
	}
	result := map[string]json.RawMessage{}
	maps.Copy(result, data)
	result["rooms"] = list
	return result, nil
}

// stickerInfo is what a sticker in Matrix keeps of the one in Zalo: the numbers that are needed to send it.
func stickerInfo(sticker model.StickerDetail) *event.BridgedSticker {
	if sticker.ID <= 0 || sticker.Type <= 0 {
		return nil
	}
	return &event.BridgedSticker{Network: stickerNetwork, ID: fmt.Sprintf("%d/%d/%d", sticker.CateID, sticker.ID, sticker.Type)}
}

// parseSticker reads the numbers of stickerInfo.
func parseSticker(info *event.FileInfo) (set, sticker, kind int, ok bool) {
	if info == nil || info.BridgedSticker == nil || info.BridgedSticker.Network != stickerNetwork {
		return 0, 0, 0, false
	}
	parts := strings.Split(info.BridgedSticker.ID, "/")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	var numbers [3]int
	for i, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil || !isNumber(part) {
			return 0, 0, 0, false
		}
		numbers[i] = number
	}
	return numbers[0], numbers[1], numbers[2], numbers[1] > 0 && numbers[2] > 0
}

// stickerStore returns all sets that Zalo offers.
func (c *ZaloClient) stickerStore(ctx context.Context, account Account) ([]model.StickerCategoryInfo, error) {
	c.sets.storeMu.Lock()
	defer c.sets.storeMu.Unlock()
	if len(c.sets.store) > 0 && time.Since(c.sets.stored) < storeAge {
		return c.sets.store, nil
	}
	sets, err := account.GetStickerStore(ctx)
	if err == nil {
		c.sets.store, c.sets.stored = sets, time.Now()
	}
	return sets, err
}

// builtInName is the set with the number 0, which every account has.
const builtInName = "Củ hành"

// withNames adds sets that are not in the store: Zalo keeps those that it doesn't offer any more for who has them.
func (c *ZaloClient) withNames(ctx context.Context, account Account, store []model.StickerCategoryInfo, sets []int) []model.StickerCategoryInfo {
	c.sets.storeMu.Lock()
	defer c.sets.storeMu.Unlock()
	known := slices.Clone(store)
	for _, set := range sets {
		if slices.ContainsFunc(store, func(each model.StickerCategoryInfo) bool { return int(each.ID) == set }) {
			continue
		}
		name := c.sets.retired[set]
		if name == "" {
			info, err := account.GetStickerCategoryInfo(ctx, set)
			if err != nil {
				c.login.Log.Err(err).Int("set", set).Msg("Failed to get the name of a set of stickers")
			}
			name = strings.TrimSpace(info.Name)
			if name == "" && set == 0 {
				name = builtInName
			}
			if c.sets.retired == nil {
				c.sets.retired = map[int]string{}
			}
			c.sets.retired[set] = name
		}
		known = append(known, model.StickerCategoryInfo{ID: model.Int(set), Name: name})
	}
	return known
}

func nameOf(store []model.StickerCategoryInfo, set int) string {
	at := slices.IndexFunc(store, func(each model.StickerCategoryInfo) bool { return int(each.ID) == set })
	if at < 0 {
		return fmt.Sprintf("Set %d", set)
	}
	return cmp.Or(strings.TrimSpace(store[at].Name), fmt.Sprintf("Set %d", set))
}

// findSets looks for sets by a part of the name, or for one by its number. Accents don't matter.
func findSets(store []model.StickerCategoryInfo, words string) []match {
	var all []match
	for _, set := range store {
		all = append(all, match{networkid.PortalID(strconv.Itoa(int(set.ID))), nameOf(store, int(set.ID))})
	}
	return pick(all, words)
}
