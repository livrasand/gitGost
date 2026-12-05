package http

import (
	"testing"
	"time"
)

func resetBotDetectionForTest() {
	botDetectionMu.Lock()
	botWriteEvents = botWriteEvents[:0]
	botRisk = botRiskNone
	botElevatedUntil = time.Time{}
	botCriticalUntil = time.Time{}
	botSuspiciousUntil = time.Time{}
	botLastAlert = make(map[botRiskLevel]time.Time)
	botDetectionMu.Unlock()
	panicMu.Lock()
	panicMode = false
	panicMu.Unlock()
}

func TestBotDetectionSuspiciousDoesNotSetPanic(t *testing.T) {
	resetBotDetectionForTest()
	for i := 0; i < 20; i++ {
		recordWriteActivity("192.0.2.1", "comment")
	}
	if got := botRiskLevelNow(); got != botRiskSuspicious {
		t.Fatalf("risk = %v, want suspicious", got)
	}
	if isPanicMode() {
		t.Fatal("suspicious activity must not activate panic mode")
	}
}

func TestBotDetectionElevatedReducesLimits(t *testing.T) {
	resetBotDetectionForTest()
	for i := 0; i < 40; i++ {
		recordWriteActivity("192.0.2."+string(rune(48+i%10)), "comment")
	}
	if got := botRiskLevelNow(); got != botRiskElevated {
		t.Fatalf("risk = %v, want elevated", got)
	}
	if !isElevatedWriteRisk() {
		t.Fatal("elevated risk should reduce write budgets")
	}
}

func TestBotDetectionCriticalActivatesPanic(t *testing.T) {
	resetBotDetectionForTest()
	for i := 0; i < 80; i++ {
		recordWriteActivity("192.0.2."+string(rune(48+i%30)), "push")
	}
	if got := botRiskLevelNow(); got != botRiskCritical {
		t.Fatalf("risk = %v, want critical", got)
	}
	if !isPanicMode() {
		t.Fatal("critical activity should activate panic mode")
	}
}
