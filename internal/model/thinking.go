package model

import "strings"

const ThinkingProviderDefault = "provider_default"

func EffectiveThinkingLevel(provider, configured string) string {
	if strings.EqualFold(strings.TrimSpace(provider), "opencode-go") {
		return ThinkingProviderDefault
	}
	return configured
}

func ThinkingLevelLabel(effective, configured string) string {
	if effective == ThinkingProviderDefault {
		return "provider default (saved preference: " + configured + ")"
	}
	return effective
}
