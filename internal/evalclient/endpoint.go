// SPDX-FileCopyrightText: 2026 Quinyte
// SPDX-License-Identifier: Apache-2.0

package evalclient

import (
	"fmt"
	"net/url"
	"strings"
)

// ReasonBindingUnsupported is the status.eval.blocked reason for a candidate
// card the eval cannot take an endpoint from (design 16 §1.1 step 2).
const ReasonBindingUnsupported = "EvalBindingUnsupported"

// Interface is one entry of an A2A 1.0 card's supportedInterfaces[], as far
// as the eval reads it. The tags are the card's protojson names, so a card
// body decodes straight into it — through encoding/json, which matches keys
// case-insensitively and keeps the last of a duplicate, so a card with both
// "tenant" and "TENANT" is read by the last of them.
type Interface struct {
	URL             string `json:"url"`
	ProtocolBinding string `json:"protocolBinding"`
	ProtocolVersion string `json:"protocolVersion"`
	// Tenant, when set, MUST be sent with every request to the interface
	// (a2a.proto at v1.0.1, AgentInterface.tenant). The eval sends none.
	Tenant string `json:"tenant"`
}

// BindingError is a card the eval cannot send a case to. Its Reason is
// EvalBindingUnsupported, and its message never quotes the card's URL: that is
// an address the agent chose, and status is no place to echo it.
type BindingError struct{ msg string }

func (e *BindingError) Error() string { return e.msg }

// Reason is the status.eval.blocked reason the error is written under.
func (e *BindingError) Reason() string { return ReasonBindingUnsupported }

// The two A2A bindings the eval speaks, as a card's protocolBinding spells
// them.
const (
	BindingHTTPJSON = "HTTP+JSON"
	BindingJSONRPC  = "JSONRPC"
)

// sendMessagePath is what the HTTP+JSON binding appends to an interface's
// path for SendMessage. A recorded path's binding is told by it: see
// BindingOf.
const sendMessagePath = "/message:send"

// BindingOf is the binding a run speaks to path, an endpoint path from
// EndpointPath: HTTP+JSON when it ends in "/message:send", and JSONRPC
// otherwise (design 33 §2). The path is all a run records
// (status.eval.endpointPath), so a restarted controller resumes on the
// binding the run began with, whatever the card says by then.
//
// EndpointPath keeps the two apart: it appends "/message:send" to every
// HTTP+JSON path, and refuses a JSON-RPC interface whose own path ends so.
func BindingOf(path string) string {
	if strings.HasSuffix(path, sendMessagePath) {
		return BindingHTTPJSON
	}
	return BindingJSONRPC
}

// EndpointPath is the path every case of a run is sent to, chosen once at run
// start from the candidate's card (design 16 §1.1 step 2, design 33 §2).
//
// It takes the first entry whose protocolBinding is HTTP+JSON and whose
// protocolVersion is 1.0. From that entry's URL it takes the path alone,
// trims one trailing "/", and appends "/message:send": "" and "/" give
// "/message:send", "/a2a" and "/a2a/" give "/a2a/message:send". The scheme,
// host and port are dropped, because the case goes to the candidate's Service
// and never to an address the card names (step 3).
//
// Only a card with no such entry falls to its first JSONRPC 1.0 entry, whose
// path is taken exactly as the card wrote it, nothing trimmed or appended: an
// agent that serves "/rpc" may answer "/rpc/" with a redirect, which the eval
// does not follow. An empty path is "/". A URL with no "//", such as
// "agent.example:8080/rpc", has no path to read and is refused rather than
// taken for an empty one; design 33 §2 does not list this refusal.
//
// A URL that does not parse, or that carries a query or a fragment, is
// refused, as is a card with neither entry. The first matching entry is the
// one judged: a refused entry is not passed over for a later one, nor a
// refused HTTP+JSON entry for a JSON-RPC one.
//
// So is a path the eval does not admit: one with any percent-escape, or with
// a byte outside ASCII letters, digits and
// "-" "." "_" "~" "/" ":" "@" "$" "&" "+" "," ";" "=". The eval records the
// path decoded, and only such a path is both recorded and sent exactly as the
// card wrote it. §1.1 does not list this refusal either (#105 item 8).
//
// An entry that names a tenant is refused too, which design 16 §1.1 does not
// list; the human decided on 2026-10-18 to keep the refusal (#108).
// A2A requires a client to send an interface's tenant with every request, and
// the eval's SendMessageRequest carries none, so sending would either be
// refused by an honest agent — failing the candidate, finally, for the eval's
// own omission — or be routed to some other tenant, whose answers the verdict
// would then certify. A refusal holds the candidate instead, as the other
// refusals do, and the reason says why.
func EndpointPath(interfaces []Interface) (string, error) {
	for _, binding := range []string{BindingHTTPJSON, BindingJSONRPC} {
		for i, in := range interfaces {
			if in.ProtocolBinding == binding && in.ProtocolVersion == "1.0" {
				return in.endpointPath(i)
			}
		}
	}
	return "", &BindingError{msg: "the candidate's card declares no supportedInterfaces[] entry with " +
		"protocolVersion 1.0 and protocolBinding HTTP+JSON or JSONRPC, the only bindings the eval speaks. " +
		"Declare one"}
}

// endpointPath is EndpointPath's judgement of the entry it chose, which is
// supportedInterfaces[i] and on one of the two bindings.
func (in Interface) endpointPath(i int) (string, error) {
	u, err := url.Parse(in.URL)
	if err != nil {
		return "", &BindingError{msg: fmt.Sprintf(
			"the candidate's card declares %s 1.0 at supportedInterfaces[%d], and its url does "+
				"not parse, so no endpoint can be taken from it. Serve a card whose first %s 1.0 "+
				"interface has a plain URL", in.ProtocolBinding, i, in.ProtocolBinding)}
	}
	// ForceQuery is a bare "?"; a "#" is always a fragment delimiter, even
	// an empty one, which url.URL keeps no trace of.
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(in.URL, "#") {
		return "", &BindingError{msg: fmt.Sprintf(
			"the candidate's card declares %s 1.0 at supportedInterfaces[%d] with a query or a "+
				"fragment in its url. The eval sends each case to the URL's path alone, so it cannot "+
				"honour either; serve the interface at a URL with neither", in.ProtocolBinding, i)}
	}
	// The eval records the path decoded (status.eval.endpointPath) and
	// sends it with url.URL's default escaping, so it admits only a path
	// that both leave as the card wrote it: one written from ASCII letters,
	// digits and pathPunctuation, with no percent-escape (#105 item 8).
	// Two checks give that. An escape of a byte inside the allowed set
	// differs from url.URL's default escaping of the decoded path, so
	// url.Parse sets RawPath, and the first check refuses it. An escape
	// of a byte outside the set decodes to that byte, and
	// pathSendsAsWritten refuses it. So an admitted path holds no escape
	// and only bytes url.URL puts on the request line unescaped: it is
	// recorded and sent exactly as written.
	// TestEveryByteIsSentAsWrittenOrRefused holds that to what Send puts
	// on the wire. Other paths are not all unsendable — "/a%20b/" would
	// go out as written — but the eval could not record them as written,
	// and a path it records is the path it sends.
	if u.RawPath != "" || !pathSendsAsWritten(u.Path) {
		return "", &BindingError{msg: fmt.Sprintf(
			"the candidate's card declares %s 1.0 at supportedInterfaces[%d] with a url whose "+
				"path is not one the eval admits: it admits only a path written with ASCII letters, digits "+
				"and %s, with no percent-escape. Serve the interface at such a path", in.ProtocolBinding, i, quotedPunctuation())}
	}
	if in.Tenant != "" {
		return "", &BindingError{msg: fmt.Sprintf(
			"the candidate's card declares %s 1.0 at supportedInterfaces[%d] with a tenant, "+
				"which A2A requires on every request to that interface. The eval sends no tenant, so "+
				"it cannot call this interface. Serve a card whose first %s 1.0 interface names no "+
				"tenant", in.ProtocolBinding, i, in.ProtocolBinding)}
	}
	if in.ProtocolBinding == BindingHTTPJSON {
		return strings.TrimSuffix(u.Path, "/") + sendMessagePath, nil
	}
	// "agent.example:8080/rpc", a URL with its scheme forgotten, parses as
	// scheme "agent.example" with the rest opaque and no path. Read as the
	// empty path it would send every case to "/", which the card never named,
	// and fail the candidate finally for it.
	if u.Opaque != "" {
		return "", &BindingError{msg: fmt.Sprintf(
			"the candidate's card declares %s 1.0 at supportedInterfaces[%d] with a url that has no "+
				"\"//\" after its scheme, or no scheme, so there is no path to read from it. Serve a card "+
				"whose first %s 1.0 interface has an absolute URL, such as \"http://host/path\"",
			in.ProtocolBinding, i, in.ProtocolBinding)}
	}
	if BindingOf(u.Path) != BindingJSONRPC {
		return "", &BindingError{msg: fmt.Sprintf(
			"the candidate's card declares %s 1.0 at supportedInterfaces[%d] with a url whose path ends "+
				"in \"/message:send\", which is how the eval records an HTTP+JSON endpoint, so it could not "+
				"tell the two apart. Serve the interface at another path", in.ProtocolBinding, i)}
	}
	if u.Path == "" {
		return "/", nil
	}
	return u.Path, nil
}

// pathPunctuation is every byte other than an ASCII letter or a digit that a card's
// path may be written with: ones url.URL puts on the request line unescaped.
const pathPunctuation = "-._~/:@$&+,;="

// quotedPunctuation is pathPunctuation as the refusal lists it.
func quotedPunctuation() string {
	q := make([]string, 0, len(pathPunctuation))
	for i := 0; i < len(pathPunctuation); i++ {
		q = append(q, `"`+pathPunctuation[i:i+1]+`"`)
	}
	return strings.Join(q, " ")
}

// pathSendsAsWritten reports whether every byte of p is an ASCII letter, a digit,
// or in pathPunctuation.
func pathSendsAsWritten(p string) bool {
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9':
		case strings.IndexByte(pathPunctuation, c) >= 0:
		default:
			return false
		}
	}
	return true
}
