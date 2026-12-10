// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"reflect"
	"testing"
)

func TestParseIngressPodLabels(t *testing.T) {
	want := map[string]string{"gateway.networking.k8s.io/gateway-name": "assayd", "empty": ""}
	got, err := parseLabels(`{"gateway.networking.k8s.io/gateway-name":"assayd","empty":""}`)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v; want %v", got, err, want)
	}
	for _, raw := range []string{``, `{}`, `null`, `[]`, `{"app":null}`, `{"app":true}`, `{"bad key":"proxy"}`, `{"app":"proxy,other=label"}`} {
		if got, err := parseLabels(raw); err == nil {
			t.Errorf("accepted %q as %v", raw, got)
		}
	}
}
