package http

import (
	"fmt"
	"sync"
	"time"

	"github.com/livrasand/gitGost/internal/github"
	"github.com/livrasand/gitGost/internal/utils"
)

type botRiskLevel int

const (
	botRiskNone botRiskLevel = iota
	botRiskSuspicious
	botRiskElevated
	botRiskCritical
)

type botWriteEvent struct {
	At     time.Time
	IP     string
	Action string
}

var (
	botDetectionMu     sync.Mutex
	botWriteEvents     = make([]botWriteEvent, 0, 256)
	botRisk            = botRiskNone
	botElevatedUntil   time.Time
	botCriticalUntil   time.Time
	botSuspiciousUntil time.Time
	botLastAlert       = make(map[botRiskLevel]time.Time)
)

const (
	botWindow           = 60 * time.Second
	botElevatedDuration = 15 * time.Minute
	botCriticalDuration = 10 * time.Minute
)

func recordWriteActivity(ip, action string) {
	now := time.Now()
	botDetectionMu.Lock()
	valid := botWriteEvents[:0]
	cutoff := now.Add(-botWindow)
	for _, event := range botWriteEvents {
		if event.At.After(cutoff) {
			valid = append(valid, event)
		}
	}
	valid = append(valid, botWriteEvent{At: now, IP: ip, Action: action})
	botWriteEvents = valid

	total := len(valid)
	ips := make(map[string]struct{})
	actions := make(map[string]int)
	for _, event := range valid {
		ips[event.IP] = struct{}{}
		actions[event.Action]++
	}

	distinctIPs := len(ips)
	actionTypes := len(actions)
	next := botRiskNone
	switch {
	case total >= 80 || distinctIPs >= 30 || (actionTypes >= 3 && total >= 40):
		next = botRiskCritical
	case total >= 40 || distinctIPs >= 20 || (actionTypes >= 2 && total >= 20):
		next = botRiskElevated
	case total >= 20 || distinctIPs >= 10:
		next = botRiskSuspicious
	}

	previous := botRisk
	botRisk = next
	if next == botRiskElevated {
		botElevatedUntil = now.Add(botElevatedDuration)
	}
	if next == botRiskSuspicious {
		botSuspiciousUntil = now.Add(5 * time.Minute)
	}
	if next == botRiskCritical && previous != botRiskCritical {
		botElevatedUntil = now.Add(botElevatedDuration)
		botCriticalUntil = now.Add(botCriticalDuration)
	}
	botDetectionMu.Unlock()

	if next > previous || (next != botRiskNone && shouldRepeatBotAlert(now, next)) {
		go notifyBotRisk(next, total, distinctIPs, actions)
	}
	if next == botRiskCritical && previous != botRiskCritical {
		panicMu.Lock()
		panicMode = true
		panicMu.Unlock()
		utils.Log("bot detection: critical write risk activated")
	}
}

func shouldRepeatBotAlert(now time.Time, level botRiskLevel) bool {
	botDetectionMu.Lock()
	defer botDetectionMu.Unlock()
	last, ok := botLastAlert[level]
	if ok && now.Sub(last) < 10*time.Minute {
		return false
	}
	botLastAlert[level] = now
	return true
}

func botRiskLevelNow() botRiskLevel {
	now := time.Now()
	botDetectionMu.Lock()
	defer botDetectionMu.Unlock()
	if botRisk == botRiskCritical && botCriticalUntil.After(now) {
		return botRiskCritical
	}
	if botRisk == botRiskElevated && botElevatedUntil.After(now) {
		return botRiskElevated
	}
	if botRisk == botRiskSuspicious && botSuspiciousUntil.After(now) {
		return botRiskSuspicious
	}
	return botRiskNone
}

func isElevatedWriteRisk() bool {
	level := botRiskLevelNow()
	return level == botRiskElevated || level == botRiskCritical
}

func expireBotRestrictions() {
	now := time.Now()
	botDetectionMu.Lock()
	criticalExpired := !botCriticalUntil.IsZero() && now.After(botCriticalUntil)
	elevatedExpired := !botElevatedUntil.IsZero() && now.After(botElevatedUntil)
	suspiciousExpired := !botSuspiciousUntil.IsZero() && now.After(botSuspiciousUntil)
	if criticalExpired {
		botCriticalUntil = time.Time{}
	}
	if elevatedExpired {
		botElevatedUntil = time.Time{}
	}
	if criticalExpired {
		botRisk = botRiskNone
		panicMu.Lock()
		panicMode = false
		panicMu.Unlock()
		utils.Log("bot detection: critical write risk expired")
	}
	if elevatedExpired && botRisk == botRiskElevated {
		botRisk = botRiskNone
	}
	if suspiciousExpired && botRisk == botRiskSuspicious {
		botRisk = botRiskNone
	}
	botDetectionMu.Unlock()
}

func notifyBotRisk(level botRiskLevel, total, distinctIPs int, actions map[string]int) {
	if ntfyAdminTopic == "" {
		return
	}
	title := "Suspicious activity · gitGost"
	message := fmt.Sprintf("%d write attempts from %d distinct IPs in the last minute.", total, distinctIPs)
	actionsSummary := ""
	for _, action := range []string{"issue", "comment", "push", "pull_request"} {
		if count := actions[action]; count > 0 {
			actionsSummary += fmt.Sprintf(" %s=%d;", action, count)
		}
	}
	if actionsSummary != "" {
		message += "\nActions:" + actionsSummary
	}

	serviceURL := github.NtfyServiceURL()
	actionsHeader := ""
	switch level {
	case botRiskSuspicious:
		title = "Suspicious activity · gitGost"
		message += "\nLevel 1 — Suspicious. No automatic write block applied."
	case botRiskElevated:
		title = "Elevated write risk · gitGost"
		message += "\nLevel 2 — Elevated risk. PR and issue creation are temporarily restricted."
		tokDeactivate := newActionToken()
		actionsHeader = fmt.Sprintf(`http, Deactivate Panic, %s/admin/panic, method=POST, body={"token":"%s","active":false}`, serviceURL, tokDeactivate)
	case botRiskCritical:
		title = "Critical write emergency · gitGost"
		message += "\nLevel 3 — Critical. Anonymous write restrictions and navigation-preserving panic mode are active."
		tokDeactivate := newActionToken()
		tokRollback := newActionToken()
		actionsHeader = fmt.Sprintf(`http, Deactivate Panic, %s/admin/panic, method=POST, body={"token":"%s","active":false}, clear=true; http, Close Burst PRs, %s/admin/rollback, method=POST, body={"token":"%s"}, clear=true`, serviceURL, tokDeactivate, serviceURL, tokRollback)
	}
	if err := github.PublishNtfyAdmin(ntfyAdminTopic, title, message, actionsHeader); err != nil {
		utils.Log("ntfy bot risk alert error: %v", err)
	}
}
