package ec2fake

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

type EC2 struct {
	mu        sync.Mutex
	Instances map[string]*Instance
	requests  map[string]*SpotRequest
	volumes   map[string]*Volume
	snapshots map[string]*Snapshot
	Refuse    func(call Call) (Reply, bool)
	// HideNewVolumes creates each volume hidden from DescribeVolumes until
	// a test shows it with SetVolume.
	HideNewVolumes bool
	launched       int
}

type Instance struct {
	ID          string
	State       string
	Type        string
	Launched    time.Time
	Hibernation bool
	Zone        string
	SpotRequest string
	StateReason string
	Tags        map[string]string
	Was         string
}

func (f *EC2) empty(call Call) Reply {
	switch call.Action {
	case "DescribeInstances":
		return DescribeInstancesReply()
	case "DescribeSpotInstanceRequests":
		return OK(`<DescribeSpotInstanceRequestsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><spotInstanceRequestSet/></DescribeSpotInstanceRequestsResponse>`)
	case "DescribeVolumes":
		return OK(`<DescribeVolumesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><volumeSet/></DescribeVolumesResponse>`)
	case "DescribeSnapshots":
		return OK(`<DescribeSnapshotsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><snapshotSet/></DescribeSnapshotsResponse>`)
	}
	return Error(http.StatusBadRequest, "InvalidInstanceID.NotFound", "no such instance in the region")
}

type SpotRequest struct {
	ID       string
	State    string
	Instance string
	Tags     map[string]string
}

func New(e *Emulator) *EC2 {
	f := &EC2{Instances: map[string]*Instance{}, requests: map[string]*SpotRequest{}, volumes: map[string]*Volume{}, snapshots: map[string]*Snapshot{}}
	for action, h := range map[string]func(Call) Reply{
		"DescribeInstances":            f.DescribeInstances,
		"StopInstances":                f.stop,
		"StartInstances":               f.start,
		"TerminateInstances":           f.terminate,
		"DescribeSpotInstanceRequests": f.describeRequests,
		"CancelSpotInstanceRequests":   f.cancel,
		"RunInstances":                 f.run,
		"CreateVolume":                 f.createVolume,
		"DescribeVolumes":              f.describeVolumes,
		"AttachVolume":                 f.attachVolume,
		"DetachVolume":                 f.detachVolume,
		"DeleteVolume":                 f.deleteVolume,
		"ModifyVolume":                 f.modifyVolume,
		"CreateSnapshot":               f.createSnapshot,
		"DescribeSnapshots":            f.describeSnapshots,
		"DeleteSnapshot":               f.deleteSnapshot,
	} {
		e.On(action, func(call Call) Reply {
			f.mu.Lock()
			defer f.mu.Unlock()
			if !strings.Contains(call.Header.Get("Authorization"), "/us-east-2/") {
				return f.empty(call)
			}
			if f.Refuse != nil {
				if reply, refused := f.Refuse(call); refused {
					return reply
				}
			}
			return h(call)
		})
	}
	return f
}

func (f *EC2) Add(i Instance, host string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i.Tags == nil {
		i.Tags = map[string]string{"lazycloud:fleet": "lazycloud-test", "lazycloud:host-id": host}
	}
	if i.Type == "" {
		i.Type = "m7i.large"
	}
	if i.Zone == "" {
		i.Zone = "us-east-2a"
	}
	f.Instances[i.ID] = &i
}

func (f *EC2) AddRequest(r SpotRequest, host string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Tags == nil {
		r.Tags = map[string]string{"lazycloud:fleet": "lazycloud-test", "lazycloud:host-id": host}
	}
	f.requests[r.ID] = &r
}

func (f *EC2) SetRequest(id string, update func(*SpotRequest)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	update(f.requests[id])
}

func (f *EC2) Set(id string, update func(*Instance)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	update(f.Instances[id])
}

func (f *EC2) Get(id string) Instance {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.Instances[id]
}

func (f *EC2) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.Instances)
}

func (f *EC2) Request(id string) SpotRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return *f.requests[id]
}

func Filters(form url.Values) map[string][]string {
	out := map[string][]string{}
	for n := 1; ; n++ {
		name := form.Get(fmt.Sprintf("Filter.%d.Name", n))
		if name == "" {
			return out
		}
		out[name] = List(form, fmt.Sprintf("Filter.%d.Value", n))
	}
}

func Matches(tags map[string]string, want map[string][]string) bool {
	for name, values := range want {
		if key, ok := strings.CutPrefix(name, "tag:"); ok && !slices.Contains(values, tags[key]) {
			return false
		}
	}
	return true
}

func (f *EC2) DescribeInstances(call Call) Reply {
	want := Filters(call.Form)
	ids := make([]string, 0, len(f.Instances))
	for id := range f.Instances {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><reservationSet>`)
	for _, id := range ids {
		i := f.Instances[id]
		if v, ok := want["instance-id"]; ok && !slices.Contains(v, i.ID) {
			continue
		}
		if v, ok := want["spot-instance-request-id"]; ok && !slices.Contains(v, i.SpotRequest) {
			continue
		}
		if !Matches(i.Tags, want) {
			continue
		}
		fmt.Fprintf(&b, `<item><reservationId>r-%s</reservationId><ownerId>111122223333</ownerId><instancesSet><item>`+
			`<instanceId>%s</instanceId><instanceType>%s</instanceType><instanceState><code>%d</code><name>%s</name></instanceState>`+
			`<launchTime>%s</launchTime><hibernationOptions><configured>%t</configured></hibernationOptions>`,
			Esc(strings.TrimPrefix(i.ID, "i-")), Esc(i.ID), Esc(i.Type), instanceStateCode(i.State), Esc(i.State),
			i.Launched.UTC().Format(time.RFC3339), i.Hibernation)
		if i.SpotRequest != "" {
			fmt.Fprintf(&b, `<spotInstanceRequestId>%s</spotInstanceRequestId><instanceLifecycle>spot</instanceLifecycle>`, Esc(i.SpotRequest))
		}
		if i.StateReason != "" {
			fmt.Fprintf(&b, `<stateReason><code>%s</code><message>%s</message></stateReason>`, Esc(i.StateReason), Esc(i.StateReason))
		}
		b.WriteString(`<tagSet>`)
		WriteTags(&b, i.Tags)
		b.WriteString(`</tagSet></item></instancesSet></item>`)
	}
	b.WriteString(`</reservationSet></DescribeInstancesResponse>`)
	return OK(b.String())
}

func WriteTags(b *strings.Builder, tags map[string]string) {
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, `<item><key>%s</key><value>%s</value></item>`, Esc(k), Esc(tags[k]))
	}
}

func (f *EC2) stateChanges(call Call, response string, move func(*Instance)) Reply {
	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?><%s xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><instancesSet>`, response)
	for _, id := range List(call.Form, "InstanceId") {
		i := f.Instances[id]
		before := i.State
		move(i)
		if i.State != before {
			i.Was = before
		}
		fmt.Fprintf(&b, `<item><instanceId>%s</instanceId><currentState><code>%d</code><name>%s</name></currentState>`+
			`<previousState><code>%d</code><name>%s</name></previousState></item>`,
			Esc(id), instanceStateCode(i.State), Esc(i.State), instanceStateCode(before), Esc(before))
	}
	fmt.Fprintf(&b, `</instancesSet></%s>`, response)
	return OK(b.String())
}

// stop stops running instances, with the state reasons TestRealEC2Fleet
// reads from EC2 after a plain stop and a hibernation.
func (f *EC2) stop(call Call) Reply {
	return f.stateChanges(call, "StopInstancesResponse", func(i *Instance) {
		if i.State != "running" && i.State != "stopping" {
			return
		}
		i.State = "stopping"
		i.StateReason = "Client.UserInitiatedShutdown"
		if call.Form.Get("Hibernate") == "true" {
			i.StateReason = "Client.UserInitiatedHibernate"
		}
	})
}

func (f *EC2) start(call Call) Reply {
	return f.stateChanges(call, "StartInstancesResponse", func(i *Instance) {
		if i.State == "stopped" {
			i.State, i.StateReason, i.Launched = "pending", "", time.Now()
		}
	})
}

func (f *EC2) terminate(call Call) Reply {
	return f.stateChanges(call, "TerminateInstancesResponse", func(i *Instance) {
		if i.State != "terminated" {
			i.State = "shutting-down"
		}
		if r, ok := f.requests[i.SpotRequest]; ok && r.State == "active" {
			f.launched++
			id := fmt.Sprintf("i-%017x", 0xf0000+f.launched)
			f.Instances[id] = &Instance{ID: id, State: "pending", Type: i.Type, Launched: time.Now(), SpotRequest: r.ID}
			r.Instance = id
		}
	})
}

func (f *EC2) describeRequests(call Call) Reply {
	ids := List(call.Form, "SpotInstanceRequestId")
	want := Filters(call.Form)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeSpotInstanceRequestsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><spotInstanceRequestSet>`)
	keys := make([]string, 0, len(f.requests))
	for id := range f.requests {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	for _, id := range keys {
		r := f.requests[id]
		if len(ids) > 0 && !slices.Contains(ids, id) {
			continue
		}
		if v, ok := want["state"]; ok && !slices.Contains(v, r.State) {
			continue
		}
		if v, ok := want["spot-instance-request-id"]; ok && !slices.Contains(v, r.ID) {
			continue
		}
		if !Matches(r.Tags, want) {
			continue
		}
		fmt.Fprintf(&b, `<item><spotInstanceRequestId>%s</spotInstanceRequestId><state>%s</state><type>persistent</type>`+
			`<instanceId>%s</instanceId><tagSet>`, Esc(r.ID), Esc(r.State), Esc(r.Instance))
		WriteTags(&b, r.Tags)
		b.WriteString(`</tagSet></item>`)
	}
	b.WriteString(`</spotInstanceRequestSet></DescribeSpotInstanceRequestsResponse>`)
	return OK(b.String())
}

func (f *EC2) cancel(call Call) Reply {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<CancelSpotInstanceRequestsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><spotInstanceRequestSet>`)
	for _, id := range List(call.Form, "SpotInstanceRequestId") {
		r, ok := f.requests[id]
		if ok && r.Tags["lazycloud:fleet"] == "" {
			return Error(http.StatusForbidden, "UnauthorizedOperation", "You are not authorized to perform this operation.")
		}
		if ok {
			r.State = "cancelled"
		}
		fmt.Fprintf(&b, `<item><spotInstanceRequestId>%s</spotInstanceRequestId><state>cancelled</state></item>`, Esc(id))
	}
	b.WriteString(`</spotInstanceRequestSet></CancelSpotInstanceRequestsResponse>`)
	return OK(b.String())
}

func (f *EC2) run(call Call) Reply {
	f.launched++
	id := fmt.Sprintf("i-%017x", 0xa0000+f.launched)
	i := &Instance{
		ID: id, State: "pending", Type: call.Form.Get("InstanceType"), Launched: time.Now(),
		Hibernation: call.Form.Get("HibernationOptions.Configured") == "true", Tags: InstanceTags(call.Form),
	}
	request := ""
	if call.Form.Get("InstanceMarketOptions.MarketType") == "spot" {
		request = fmt.Sprintf("sir-%08d", f.launched)
		f.requests[request] = &SpotRequest{ID: request, State: "active", Instance: id, Tags: SpecTags(call.Form, "spot-instances-request")}
		i.SpotRequest = request
	}
	f.Instances[id] = i
	if request != "" {
		request = "<spotInstanceRequestId>" + Esc(request) + "</spotInstanceRequestId>"
	}
	return OK(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId>
<reservationId>r-0f00000000000000a</reservationId><ownerId>111122223333</ownerId><groupSet/><instancesSet><item>
<instanceId>%s</instanceId><imageId>ami-0resolved</imageId><instanceState><code>0</code><name>pending</name></instanceState>
<instanceType>%s</instanceType><placement><availabilityZone>us-east-2a</availabilityZone><tenancy>default</tenancy></placement>
%s</item></instancesSet></RunInstancesResponse>`, Esc(id), Esc(i.Type), request))
}
