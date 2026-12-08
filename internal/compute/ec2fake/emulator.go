package ec2fake

import (
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
)

type Emulator struct {
	t   testing.TB
	url string

	mu       sync.Mutex
	handlers map[string]Handler
	log      []Call
}

type Call struct {
	Action    string
	Form      url.Values
	Header    http.Header
	Host      string
	AccessKey string
	Body      []byte
}

type Reply struct {
	Status int
	Body   string
}

type Handler func(Call) Reply

func NewEmulator(t testing.TB) *Emulator {
	t.Helper()
	a := &Emulator{t: t, handlers: map[string]Handler{}}
	server := httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(server.Close)
	a.url = server.URL
	a.On("DescribeSpotInstanceRequests", func(Call) Reply {
		return OK(`<DescribeSpotInstanceRequestsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><spotInstanceRequestSet/></DescribeSpotInstanceRequestsResponse>`)
	})
	return a
}

var credentialPattern = regexp.MustCompile(`Credential=([^/,\s]+)/`)

func (a *Emulator) serve(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	call := Call{Action: r.Form.Get("Action"), Form: r.Form, Header: r.Header.Clone(), Host: r.Host}
	contentType := "text/xml"
	// The JSON protocols, such as Service Quotas', name the action in a
	// header and carry their input as the body.
	if target := r.Header.Get("X-Amz-Target"); target != "" {
		_, call.Action, _ = strings.Cut(target, ".")
		call.Body, _ = io.ReadAll(r.Body)
		contentType = "application/x-amz-json-1.1"
	}
	if m := credentialPattern.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
		call.AccessKey = m[1]
	}
	a.mu.Lock()
	a.log = append(a.log, call)
	handler := a.handlers[call.Action]
	a.mu.Unlock()
	reply := Reply{Status: http.StatusBadRequest, Body: queryErrorBody("InvalidAction", "no handler for "+call.Action)}
	if handler == nil {
		a.t.Errorf("unexpected AWS call %s: %v", call.Action, call.Form)
	} else {
		reply = handler(call)
	}
	if reply.Status == 0 {
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = conn.Close()
		}
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Amzn-Requestid", "req-0000")
	w.WriteHeader(reply.Status)
	_, _ = w.Write([]byte(reply.Body))
}

func (a *Emulator) On(action string, h Handler) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.handlers[action] = h
}

func (a *Emulator) Handler(action string) Handler {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.handlers[action]
}

func (a *Emulator) Calls(action string) []Call {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []Call
	for _, c := range a.log {
		if c.Action == action {
			out = append(out, c)
		}
	}
	return out
}

func (a *Emulator) URL() string { return a.url }

func List(form url.Values, prefix string) []string {
	var out []string
	for n := 1; ; n++ {
		v, ok := form[fmt.Sprintf("%s.%d", prefix, n)]
		if !ok {
			return out
		}
		out = append(out, v...)
	}
}

func InstanceTags(form url.Values) map[string]string { return SpecTags(form, "instance") }

func SpecTags(form url.Values, kind string) map[string]string {
	for s := 1; ; s++ {
		prefix := fmt.Sprintf("TagSpecification.%d.", s)
		resource, ok := form[prefix+"ResourceType"]
		if !ok {
			return nil
		}
		if resource[0] != kind {
			continue
		}
		tags := map[string]string{}
		for n := 1; ; n++ {
			key := form.Get(fmt.Sprintf("%sTag.%d.Key", prefix, n))
			if key == "" {
				return tags
			}
			tags[key] = form.Get(fmt.Sprintf("%sTag.%d.Value", prefix, n))
		}
	}
}

func Esc(s string) string { return html.EscapeString(s) }

func OK(body string) Reply { return Reply{Status: http.StatusOK, Body: body} }

func Error(status int, code, message string) Reply {
	return Reply{Status: status, Body: fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<Response><Errors><Error><Code>%s</Code><Message>%s</Message></Error></Errors><RequestID>req-0000</RequestID></Response>`,
		Esc(code), Esc(message))}
}

func queryErrorBody(code, message string) string {
	return fmt.Sprintf(`<ErrorResponse><Error><Type>Sender</Type><Code>%s</Code><Message>%s</Message></Error><RequestId>req-0000</RequestId></ErrorResponse>`,
		Esc(code), Esc(message))
}

func QueryError(status int, code, message string) Reply {
	return Reply{Status: status, Body: queryErrorBody(code, message)}
}

type ListedInstance struct {
	ID    string
	State string
	Tags  map[string]string
}

func instanceStateCode(state string) int {
	switch state {
	case "running":
		return 16
	case "shutting-down":
		return 32
	case "terminated":
		return 48
	case "stopping":
		return 64
	case "stopped":
		return 80
	}
	return 0
}

func DescribeInstancesReply(instances ...ListedInstance) Reply {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><reservationSet>`)
	for _, i := range instances {
		fmt.Fprintf(&b, `<item><reservationId>r-%s</reservationId><ownerId>111122223333</ownerId><instancesSet><item>`+
			`<instanceId>%s</instanceId><instanceState><code>%d</code><name>%s</name></instanceState><tagSet>`,
			Esc(strings.TrimPrefix(i.ID, "i-")), Esc(i.ID), instanceStateCode(i.State), Esc(i.State))
		keys := make([]string, 0, len(i.Tags))
		for k := range i.Tags {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, `<item><key>%s</key><value>%s</value></item>`, Esc(k), Esc(i.Tags[k]))
		}
		b.WriteString(`</tagSet></item></instancesSet></item>`)
	}
	b.WriteString(`</reservationSet></DescribeInstancesResponse>`)
	return OK(b.String())
}
