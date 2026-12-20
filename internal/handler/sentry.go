package handler

import (
	"strings"

	"github.com/getsentry/sentry-go"
)

// SentryClientOptions builds the fail-safe Sentry SDK configuration with Free Plan quota
// protection (10% trace sampling, 100% error capture) and strict PII / credential scrubbing
// (closing Security Risk Register R6).
func SentryClientOptions(dsn, environment string) sentry.ClientOptions {
	return sentry.ClientOptions{
		Dsn:              strings.TrimSpace(dsn),
		Environment:      strings.TrimSpace(environment),
		SampleRate:       1.0,
		TracesSampleRate: 0.1,
		SendDefaultPII:   false,
		AttachStacktrace: true,
		BeforeSend:       ScrubSentryEvent,
	}
}

// ScrubSentryEvent strips sensitive headers, cookies, query strings, and request bodies
// before any event leaves the process for Sentry.
func ScrubSentryEvent(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
	if event == nil {
		return nil
	}
	if event.Request != nil {
		// The route tag retains the endpoint template without raw path tokens.
		event.Request.URL = ""
		event.Request.Cookies = ""
		event.Request.QueryString = ""
		if event.Request.Data != "" {
			event.Request.Data = "[REDACTED]"
		}
		if event.Request.Headers != nil {
			for k := range event.Request.Headers {
				lower := strings.ToLower(k)
				if lower == "authorization" || lower == "cookie" || lower == "set-cookie" || lower == "referer" ||
					strings.Contains(lower, "secret") || strings.Contains(lower, "token") || strings.Contains(lower, "pin") || strings.Contains(lower, "key") {
					event.Request.Headers[k] = "[REDACTED]"
				}
			}
		}
	}
	return event
}
