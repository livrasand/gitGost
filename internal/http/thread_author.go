package http

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

var gosterAdjectives = []string{
	"amber", "brave", "calm", "clever", "cozy", "daring", "eager", "gentle",
	"glad", "golden", "happy", "honest", "humble", "jolly", "keen", "kind",
	"lively", "lucky", "mellow", "merry", "nimble", "noble", "patient", "playful",
	"plucky", "proud", "quiet", "rapid", "serene", "steady", "sunny", "vivid",
}

var gosterNouns = []string{
	"otter", "falcon", "badger", "heron", "lynx", "marten", "osprey", "pika",
	"quail", "raven", "sable", "sparrow", "stoat", "thrush", "viper", "walrus",
	"weasel", "wren", "yak", "zebra", "bison", "cobra", "crane", "eagle",
	"finch", "gecko", "hare", "ibis", "kestrel", "lemur", "mole", "mouse",
}

func gosterAvatarURL(hash string) string {
	if hash == "" {
		hash = "gitgost"
	}
	// Same avatar as the web UI (boring-avatars beam, square, default palette).
	return "https://source.boringavatars.com/beam/24/" + hash + "?square&colors=92A1C6,146A7C,F0AB3D,C271B4,C20D90"
}

func gosterAlias(hash string) string {
	if len(hash) < 4 {
		return "anon-" + hash
	}
	b1, err1 := strconv.ParseUint(hash[0:2], 16, 8)
	b2, err2 := strconv.ParseUint(hash[2:4], 16, 8)
	if err1 != nil || err2 != nil {
		return "anon-" + hash[:4]
	}
	return gosterAdjectives[b1%uint64(len(gosterAdjectives))] + "-" + gosterNouns[b2%uint64(len(gosterNouns))]
}

var threadAuthorStore = newBoundedMap[string](10000, 0)

func threadAuthorKey(kind, owner, repo string, number int) string {
	return fmt.Sprintf("%s:%s/%s#%d", strings.ToLower(kind), strings.ToLower(owner), strings.ToLower(repo), number)
}

func storeThreadAuthor(ctx context.Context, kind, owner, repo string, number int, hash string) {
	if hash == "" || number <= 0 {
		return
	}
	kind = strings.ToLower(kind)
	owner = strings.ToLower(owner)
	repo = strings.ToLower(repo)
	threadAuthorStore.Set(threadAuthorKey(kind, owner, repo, number), hash)
	if dbClient != nil {
		_ = dbClient.UpsertThreadAuthor(ctx, kind, owner, repo, number, hash)
	}
}

func threadAuthorHash(ctx context.Context, kind, owner, repo string, number int) string {
	key := threadAuthorKey(kind, owner, repo, number)
	if hash, ok := threadAuthorStore.Get(key); ok {
		return hash
	}
	if dbClient != nil {
		if hash, err := dbClient.GetThreadAuthor(ctx, strings.ToLower(kind), strings.ToLower(owner), strings.ToLower(repo), number); err == nil && hash != "" {
			threadAuthorStore.Set(key, hash)
			return hash
		}
	}
	return ""
}

func isThreadAuthor(ctx context.Context, kind, owner, repo string, number int, hash string) bool {
	return hash != "" && threadAuthorHash(ctx, kind, owner, repo, number) == hash
}
