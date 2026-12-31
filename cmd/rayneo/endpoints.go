package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"github.com/VanceHud/rayneo-cli/internal/api"
)

// RayNeo AI 1.1.10 moved the lifelog timeline and full-event endpoints:
//
//	events list : GET /lifelog/api/v3/events?date=&timezone=   (v2 is the app's alternate path)
//	event full  : GET /lifelog/api/v2/events/{id}/full
//
// Older gateways only expose v1. The helpers below try the newest path first
// and fall back on non-auth failures so the CLI works with both app versions.
const (
	lifelogEventsV3 = "/lifelog/api/v3/events"
	lifelogEventsV2 = "/lifelog/api/v2/events"
	lifelogEventsV1 = "/lifelog/api/v1/events"
)

// apiResponseOK reports whether the gateway returned {"code":0,...}.
func apiResponseOK(body []byte) bool {
	var r struct {
		Code *int `json:"code"`
	}
	if json.Unmarshal(body, &r) != nil || r.Code == nil {
		return false
	}
	return *r.Code == 0
}

// apiResponseOKWithData is like apiResponseOK but also requires a non-null
// "data" payload (used for event-full lookups so a missing event falls through).
func apiResponseOKWithData(body []byte) bool {
	var r struct {
		Code *int            `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(body, &r) != nil || r.Code == nil || *r.Code != 0 {
		return false
	}
	return len(r.Data) > 0 && string(r.Data) != "null"
}

func gatewaySuccess(resp *http.Response, body []byte) bool {
	if resp != nil && resp.StatusCode >= 400 {
		return false
	}
	return apiResponseOK(body)
}

func gatewaySuccessWithData(resp *http.Response, body []byte) bool {
	if resp != nil && resp.StatusCode >= 400 {
		return false
	}
	return apiResponseOKWithData(body)
}

// fetchEventListQuery fetches one day's events. It tries v3 (1.1.10), then v2,
// then v1, falling back only when the gateway rejects the path (404/405 or a
// non-zero business code). Authentication failures are returned immediately so
// the caller can surface the broker/refresh guidance.
func fetchEventListQuery(cl *api.Client, q url.Values) (*http.Response, []byte, error) {
	paths := []string{lifelogEventsV3, lifelogEventsV2, lifelogEventsV1}
	var lastResp *http.Response
	var lastBody []byte
	var lastErr error
	for _, path := range paths {
		resp, body, err := callWithAuth(cl, "GET", path, q, nil)
		if err != nil {
			lastErr = err
			continue
		}
		if authExpired(body) || (resp != nil && resp.StatusCode == http.StatusUnauthorized) {
			return resp, body, nil
		}
		if gatewaySuccess(resp, body) {
			return resp, body, nil
		}
		lastResp, lastBody, lastErr = resp, body, nil
	}
	if lastErr != nil && lastResp == nil {
		return nil, nil, lastErr
	}
	return lastResp, lastBody, nil
}

// fetchEventList fetches one day's events with the date/timezone query pair.
func fetchEventList(cl *api.Client, date, tz string) (*http.Response, []byte, error) {
	q := url.Values{"date": {date}, "timezone": {tz}}
	return fetchEventListQuery(cl, q)
}

// fetchEventFullRaw fetches the full event detail (incl. transcriptionContents).
// It tries v2 (1.1.10) first and falls back to the v1 path for older gateways.
func fetchEventFullRaw(cl *api.Client, eventID string) ([]byte, error) {
	paths := []string{
		"/lifelog/api/v2/events/" + eventID + "/full",
		"/lifelog/api/v1/events/" + eventID + "/full",
	}
	var lastErr error
	for _, path := range paths {
		resp, body, err := callWithAuth(cl, "GET", path, nil, nil)
		if err != nil {
			lastErr = err
			continue
		}
		if authExpired(body) || (resp != nil && resp.StatusCode == http.StatusUnauthorized) {
			return nil, fmt.Errorf("authentication expired")
		}
		if gatewaySuccessWithData(resp, body) {
			return body, nil
		}
		var r struct {
			Code    int    `json:"code"`
			Msg     string `json:"msg"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &r)
		msg := r.Msg
		if msg == "" {
			msg = r.Message
		}
		if msg == "" {
			status := 0
			if resp != nil {
				status = resp.StatusCode
			}
			msg = fmt.Sprintf("HTTP %d", status)
		}
		lastErr = fmt.Errorf("%s: code=%d msg=%s", path, r.Code, msg)
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("event %s: no full-detail endpoint available", eventID)
	}
	return nil, lastErr
}
