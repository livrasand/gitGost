package http

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/livrasand/gitGost/internal/config"
)

type writeLimit struct {
	max    int
	window time.Duration
}

type writeBudgetConfig struct {
	ipMinute writeLimit
	ipHour   writeLimit
	ipDay    writeLimit
	ipRepo   writeLimit
	repo     writeLimit
	instance writeLimit
}

var (
	writeBudgetMu            sync.Mutex
	writeBudgets             = map[string]*writeBudgetStore{}
	activeWriteBudgetConfigs = map[string]writeBudgetConfig{}
)

func setWriteBudgets(cfg *config.Config) {
	writeBudgetMu.Lock()
	defer writeBudgetMu.Unlock()
	activeWriteBudgetConfigs["issue"] = issueWriteConfig(cfg)
	activeWriteBudgetConfigs["pull_request"] = prWriteConfig(cfg)
	activeWriteBudgetConfigs["comment"] = commentWriteConfig(cfg)
	activeWriteBudgetConfigs["push"] = pushWriteConfig(cfg)
	writeBudgets = map[string]*writeBudgetStore{}
}

func currentWriteBudget(action string) writeBudgetConfig {
	writeBudgetMu.Lock()
	defer writeBudgetMu.Unlock()
	if cfg, ok := activeWriteBudgetConfigs[action]; ok {
		return cfg
	}
	cfg := config.Load()
	switch action {
	case "issue":
		return issueWriteConfig(cfg)
	case "pull_request":
		return prWriteConfig(cfg)
	case "comment":
		return commentWriteConfig(cfg)
	case "push":
		return pushWriteConfig(cfg)
	default:
		return writeBudgetConfig{}
	}
}

type writeBudgetStore struct {
	ip       *boundedMap[[]time.Time]
	ipRepo   *boundedMap[[]time.Time]
	repo     *boundedMap[[]time.Time]
	instance *boundedMap[[]time.Time]
}

func newWriteBudgetStore(maxEntries int) *writeBudgetStore {
	return &writeBudgetStore{
		ip:       newBoundedMap[[]time.Time](maxEntries, 24*time.Hour),
		ipRepo:   newBoundedMap[[]time.Time](maxEntries, 24*time.Hour),
		repo:     newBoundedMap[[]time.Time](maxEntries, 24*time.Hour),
		instance: newBoundedMap[[]time.Time](maxEntries, 24*time.Hour),
	}
}

func issueWriteConfig(cfg *config.Config) writeBudgetConfig {
	return writeBudgetConfig{
		ipDay:    writeLimit{max: 6, window: 24 * time.Hour},
		ipRepo:   writeLimit{max: 2, window: 6 * time.Hour},
		repo:     writeLimit{max: 10, window: 6 * time.Hour},
		instance: writeLimit{max: cfg.WriteInstanceIssueLimit, window: cfg.WriteInstanceIssueWindow},
	}
}

func prWriteConfig(cfg *config.Config) writeBudgetConfig {
	return writeBudgetConfig{
		ipDay:    writeLimit{max: 5, window: 24 * time.Hour},
		ipRepo:   writeLimit{max: 2, window: 6 * time.Hour},
		repo:     writeLimit{max: 10, window: 6 * time.Hour},
		instance: writeLimit{max: cfg.WriteInstancePRLimit, window: cfg.WriteInstancePRWindow},
	}
}

func commentWriteConfig(cfg *config.Config) writeBudgetConfig {
	return writeBudgetConfig{
		ipMinute: writeLimit{max: 5, window: time.Minute},
		ipHour:   writeLimit{max: 30, window: time.Hour},
		ipRepo:   writeLimit{max: 10, window: time.Hour},
		repo:     writeLimit{max: 60, window: time.Hour},
		instance: writeLimit{max: cfg.WriteInstanceCommentLimit, window: cfg.WriteInstanceCommentWindow},
	}
}

func pushWriteConfig(cfg *config.Config) writeBudgetConfig {
	return writeBudgetConfig{
		ipHour:   writeLimit{max: 5, window: time.Hour},
		ipRepo:   writeLimit{max: 5, window: time.Hour},
		repo:     writeLimit{max: 20, window: time.Hour},
		instance: writeLimit{max: cfg.WriteInstancePushLimit, window: cfg.WriteInstancePushWindow},
	}
}

func effectiveRepoLimit(base writeLimit, maintainerLimit int) writeLimit {
	if maintainerLimit > 0 && maintainerLimit < base.max {
		return writeLimit{max: maintainerLimit, window: base.window}
	}
	return base
}

func reducedWriteLimit(max int) int {
	if max <= 1 {
		return 1
	}
	return max / 2
}

func reserveWriteBudget(action, ip, repo string, now time.Time, cfg writeBudgetConfig, maintainerRepoLimit int) (string, bool) {
	writeBudgetMu.Lock()
	defer writeBudgetMu.Unlock()

	reducedRisk := isElevatedWriteRisk()

	store := writeBudgets[action]
	if store == nil {
		store = newWriteBudgetStore(100000)
		writeBudgets[action] = store
	}

	ipKey := ip
	ipRepoKey := ip + "|" + strings.ToLower(repo)
	repoKey := strings.ToLower(repo)
	instanceKey := "instance"

	limits := []struct {
		name  string
		store *boundedMap[[]time.Time]
		key   string
		limit writeLimit
	}{
		{"per-IP", store.ip, ipKey, cfg.ipMinute},
		{"per-IP", store.ip, ipKey, cfg.ipHour},
		{"per-IP", store.ip, ipKey, cfg.ipDay},
		{"per-IP and repository", store.ipRepo, ipRepoKey, cfg.ipRepo},
		{"per repository", store.repo, repoKey, effectiveRepoLimit(cfg.repo, maintainerRepoLimit)},
		{"instance-wide", store.instance, instanceKey, cfg.instance},
	}

	for _, dimension := range limits {
		if dimension.limit.max <= 0 {
			continue
		}
		limit := dimension.limit
		if reducedRisk {
			limit.max = reducedWriteLimit(limit.max)
		}
		times, _ := dimension.store.Peek(dimension.key)
		valid := pruneOldBudgetTimes(times, now, limit.window)
		if len(valid) >= limit.max {
			return fmt.Sprintf("elevated-risk rate limit: max %d %s write(s) per %s", limit.max, strings.ReplaceAll(action, "_", " "), durationText(limit.window)), false
		}
	}

	if cfg.ipMinute.max > 0 || cfg.ipHour.max > 0 || cfg.ipDay.max > 0 {
		appendBudgetTime(store.ip, ipKey, now)
	}
	if cfg.ipRepo.max > 0 {
		appendBudgetTime(store.ipRepo, ipRepoKey, now)
	}
	repoLimit := effectiveRepoLimit(cfg.repo, maintainerRepoLimit)
	if repoLimit.max > 0 {
		appendBudgetTime(store.repo, repoKey, now)
	}
	if cfg.instance.max > 0 {
		appendBudgetTime(store.instance, instanceKey, now)
	}
	return "", true
}

func appendBudgetTime(store *boundedMap[[]time.Time], key string, now time.Time) {
	times, _ := store.Peek(key)
	store.Set(key, append(times, now))
}

func pruneOldBudgetTimes(times []time.Time, now time.Time, window time.Duration) []time.Time {
	valid := make([]time.Time, 0, len(times)+1)
	for _, at := range times {
		if now.Sub(at) < window {
			valid = append(valid, at)
		}
	}
	return valid
}

func releaseWriteBudget(action, ip, repo string, at time.Time) {
	writeBudgetMu.Lock()
	defer writeBudgetMu.Unlock()
	store := writeBudgets[action]
	if store == nil {
		return
	}
	removeBudgetTime(store.ip, ip, at)
	removeBudgetTime(store.ipRepo, ip+"|"+strings.ToLower(repo), at)
	removeBudgetTime(store.repo, strings.ToLower(repo), at)
	removeBudgetTime(store.instance, "instance", at)
}

func removeBudgetTime(store *boundedMap[[]time.Time], key string, at time.Time) {
	times, ok := store.Peek(key)
	if !ok {
		return
	}
	for i := len(times) - 1; i >= 0; i-- {
		if times[i].Equal(at) {
			store.Set(key, append(times[:i], times[i+1:]...))
			break
		}
	}
}
