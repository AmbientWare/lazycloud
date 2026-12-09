package ec2fake

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Volume struct {
	ID          string
	State       string
	Zone        string
	SnapshotID  string
	ClientToken string
	SizeGiB     int
	TargetGiB   int
	IOPS        int
	Throughput  int
	Created     time.Time
	Tags        map[string]string
	Attachment  *Attachment
	// Hidden makes DescribeVolumes answer as if the volume did not exist,
	// which EC2 documents for a resource it just created.
	Hidden bool
	// Busy keeps a detach that is not forced unfinished, as EC2 does while
	// the instance still has the device in use.
	Busy    bool
	request string
}

type Attachment struct {
	Instance string
	Device   string
	State    string
	forced   bool
}

type Snapshot struct {
	ID      string
	Volume  string
	State   string
	SizeGiB int
	Started time.Time
	Tags    map[string]string
}

// Settle finishes what EC2 finishes on its own after a call returns:
// volumes being created, attached, deleted and modified, and pending
// snapshots. It frees the volumes of terminated instances, which real EC2
// did 10 to 26 s after the termination.
func (f *EC2) Settle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, v := range f.volumes {
		switch v.State {
		case "creating":
			v.State = "available"
		case "deleting":
			delete(f.volumes, id)
			continue
		}
		v.SizeGiB = max(v.SizeGiB, v.TargetGiB)
		a := v.Attachment
		if a == nil {
			continue
		}
		instance, known := f.Instances[a.Instance]
		switch {
		case known && instance.State == "terminated", a.State == "detaching" && (a.forced || !v.Busy):
			v.Attachment, v.State = nil, "available"
		case a.State == "attaching":
			a.State = "attached"
		}
	}
	for _, s := range f.snapshots {
		if s.State == "pending" {
			s.State = "completed"
		}
	}
}

func (f *EC2) Volumes() []Volume {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Volume, 0, len(f.volumes))
	for _, v := range f.volumes {
		out = append(out, *v)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

func (f *EC2) SetVolume(id string, update func(*Volume)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	update(f.volumes[id])
}

func (f *EC2) Snapshots() []Snapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Snapshot, 0, len(f.snapshots))
	for _, s := range f.snapshots {
		out = append(out, *s)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out
}

func number(call Call, name string) int {
	n, _ := strconv.Atoi(call.Form.Get(name))
	return n
}

func missingVolume(id string) Reply {
	return Error(http.StatusBadRequest, "InvalidVolume.NotFound", fmt.Sprintf("The volume '%s' does not exist.", id))
}

// createVolume follows EC2's client token rule: a token replayed with the
// same parameters returns the first volume, and one replayed with other
// parameters, the Availability Zone aside, is IdempotentParameterMismatch.
func (f *EC2) createVolume(call Call) Reply {
	token := call.Form.Get("ClientToken")
	request := call.Form.Encode()
	if zoneless, err := url.ParseQuery(request); err == nil {
		zoneless.Del("AvailabilityZone")
		request = zoneless.Encode()
	}
	var v *Volume
	for _, existing := range f.volumes {
		if token != "" && existing.ClientToken == token {
			v = existing
		}
	}
	switch {
	case v != nil && v.request != request:
		return Error(http.StatusBadRequest, "IdempotentParameterMismatch",
			"The request uses the same client token as a previous, but non-identical request.")
	case v == nil:
		f.launched++
		v = &Volume{
			ID: fmt.Sprintf("vol-%017x", 0xb0000+f.launched), State: "creating", Zone: call.Form.Get("AvailabilityZone"),
			SnapshotID: call.Form.Get("SnapshotId"), ClientToken: token, SizeGiB: number(call, "Size"),
			IOPS: number(call, "Iops"), Throughput: number(call, "Throughput"), Created: time.Now(), Tags: SpecTags(call.Form, "volume"),
			Hidden: f.HideNewVolumes, request: request,
		}
		if snapshot, ok := f.snapshots[v.SnapshotID]; ok {
			v.SizeGiB = max(v.SizeGiB, snapshot.SizeGiB)
		} else if v.SnapshotID != "" {
			return Error(http.StatusBadRequest, "InvalidSnapshot.NotFound", fmt.Sprintf("The snapshot '%s' does not exist.", v.SnapshotID))
		}
		f.volumes[v.ID] = v
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<CreateVolumeResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId>`)
	writeVolume(&b, v, false)
	b.WriteString(`</CreateVolumeResponse>`)
	return OK(b.String())
}

func writeVolume(b *strings.Builder, v *Volume, attachments bool) {
	fmt.Fprintf(b, `<volumeId>%s</volumeId><size>%d</size><snapshotId>%s</snapshotId><availabilityZone>%s</availabilityZone>`+
		`<status>%s</status><createTime>%s</createTime>`,
		Esc(v.ID), v.SizeGiB, Esc(v.SnapshotID), Esc(v.Zone), Esc(v.State), v.Created.UTC().Format(time.RFC3339))
	if attachments {
		b.WriteString(`<attachmentSet>`)
		if a := v.Attachment; a != nil {
			b.WriteString(`<item>`)
			writeAttachment(b, v.ID, a)
			b.WriteString(`<deleteOnTermination>false</deleteOnTermination></item>`)
		}
		b.WriteString(`</attachmentSet>`)
	}
	b.WriteString(`<tagSet>`)
	WriteTags(b, v.Tags)
	fmt.Fprintf(b, `</tagSet><volumeType>gp3</volumeType><iops>%d</iops><encrypted>true</encrypted>`+
		`<multiAttachEnabled>false</multiAttachEnabled><throughput>%d</throughput>`, v.IOPS, v.Throughput)
}

func writeAttachment(b *strings.Builder, volume string, a *Attachment) {
	fmt.Fprintf(b, `<volumeId>%s</volumeId><instanceId>%s</instanceId><device>%s</device><status>%s</status>`+
		`<attachTime>2026-01-01T00:00:00.000Z</attachTime>`, Esc(volume), Esc(a.Instance), Esc(a.Device), Esc(a.State))
}

func hasTagKey(tags map[string]string, keys []string) bool {
	for _, key := range keys {
		if _, ok := tags[key]; ok {
			return true
		}
	}
	return false
}

func (f *EC2) describeVolumes(call Call) Reply {
	want := Filters(call.Form)
	ids := List(call.Form, "VolumeId")
	for _, id := range ids {
		if v, ok := f.volumes[id]; !ok || v.Hidden {
			return missingVolume(id)
		}
	}
	keys := make([]string, 0, len(f.volumes))
	for id := range f.volumes {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeVolumesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><volumeSet>`)
	for _, id := range keys {
		v := f.volumes[id]
		if v.Hidden || (len(ids) > 0 && !slices.Contains(ids, id)) {
			continue
		}
		if values, ok := want["volume-id"]; ok && !slices.Contains(values, id) {
			continue
		}
		if values, ok := want["status"]; ok && !slices.Contains(values, v.State) {
			continue
		}
		if values, ok := want["attachment.instance-id"]; ok && (v.Attachment == nil || !slices.Contains(values, v.Attachment.Instance)) {
			continue
		}
		if keys, ok := want["tag-key"]; ok && !hasTagKey(v.Tags, keys) {
			continue
		}
		if !Matches(v.Tags, want) {
			continue
		}
		b.WriteString(`<item>`)
		writeVolume(&b, v, true)
		b.WriteString(`</item>`)
	}
	b.WriteString(`</volumeSet></DescribeVolumesResponse>`)
	return OK(b.String())
}

func (f *EC2) attachVolume(call Call) Reply {
	id, instance, device := call.Form.Get("VolumeId"), call.Form.Get("InstanceId"), call.Form.Get("Device")
	v, ok := f.volumes[id]
	if !ok {
		return missingVolume(id)
	}
	i, ok := f.Instances[instance]
	if !ok {
		return Error(http.StatusBadRequest, "InvalidInstanceID.NotFound", fmt.Sprintf("The instance ID '%s' does not exist", instance))
	}
	if i.State != "running" && i.State != "stopped" {
		return Error(http.StatusBadRequest, "IncorrectInstanceState", fmt.Sprintf("Instance '%s' is not 'running' or 'stopped'.", instance))
	}
	switch {
	case v.Attachment != nil:
		return Error(http.StatusBadRequest, "VolumeInUse", fmt.Sprintf("%s is already attached to an instance", id))
	case v.State != "available":
		return Error(http.StatusBadRequest, "IncorrectState", fmt.Sprintf("Volume '%s' is in the '%s' state.", id, v.State))
	case v.Zone != i.Zone:
		return Error(http.StatusBadRequest, "InvalidVolume.ZoneMismatch",
			fmt.Sprintf("The volume '%s' is not in the same availability zone as instance '%s'", id, instance))
	}
	for _, other := range f.volumes {
		if other.Attachment != nil && other.Attachment.Instance == instance && other.Attachment.Device == device {
			return Error(http.StatusBadRequest, "InvalidParameterValue",
				fmt.Sprintf("Invalid value '%s' for unixDevice. Attachment point %s is already in use", device, device))
		}
	}
	v.Attachment, v.State = &Attachment{Instance: instance, Device: device, State: "attaching"}, "in-use"
	return attachmentReply("AttachVolumeResponse", id, v.Attachment)
}

func (f *EC2) detachVolume(call Call) Reply {
	id, instance := call.Form.Get("VolumeId"), call.Form.Get("InstanceId")
	v, ok := f.volumes[id]
	if !ok {
		return missingVolume(id)
	}
	a := v.Attachment
	switch {
	case a == nil:
		return Error(http.StatusBadRequest, "IncorrectState", fmt.Sprintf("Volume '%s' is in the '%s' state.", id, v.State))
	case instance != "" && a.Instance != instance:
		return Error(http.StatusBadRequest, "InvalidAttachment.NotFound",
			fmt.Sprintf("The volume '%s' is not attached to instance '%s'", id, instance))
	}
	a.State, a.forced = "detaching", a.forced || call.Form.Get("Force") == "true"
	return attachmentReply("DetachVolumeResponse", id, a)
}

func attachmentReply(response, volume string, a *Attachment) Reply {
	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?>
<%s xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId>`, response)
	writeAttachment(&b, volume, a)
	fmt.Fprintf(&b, `</%s>`, response)
	return OK(b.String())
}

func (f *EC2) deleteVolume(call Call) Reply {
	id := call.Form.Get("VolumeId")
	v, ok := f.volumes[id]
	if !ok {
		return missingVolume(id)
	}
	switch {
	case v.Attachment != nil:
		return Error(http.StatusBadRequest, "VolumeInUse", fmt.Sprintf("Volume %s is currently attached to %s", id, v.Attachment.Instance))
	case v.State != "available" && v.State != "error":
		return Error(http.StatusBadRequest, "IncorrectState", fmt.Sprintf("Volume '%s' is in the '%s' state.", id, v.State))
	}
	v.State = "deleting"
	return OK(`<DeleteVolumeResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><return>true</return></DeleteVolumeResponse>`)
}

func (f *EC2) modifyVolume(call Call) Reply {
	id := call.Form.Get("VolumeId")
	v, ok := f.volumes[id]
	if !ok {
		return missingVolume(id)
	}
	if v.TargetGiB > v.SizeGiB {
		return Error(http.StatusBadRequest, "IncorrectModificationState",
			fmt.Sprintf("Volume %s is currently being modified and cannot be modified again", id))
	}
	v.TargetGiB = number(call, "Size")
	return OK(fmt.Sprintf(`<ModifyVolumeResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId>`+
		`<volumeModification><volumeId>%s</volumeId><modificationState>modifying</modificationState><targetSize>%d</targetSize>`+
		`<originalSize>%d</originalSize></volumeModification></ModifyVolumeResponse>`, Esc(id), v.TargetGiB, v.SizeGiB))
}

func writeSnapshot(b *strings.Builder, s *Snapshot) {
	fmt.Fprintf(b, `<snapshotId>%s</snapshotId><volumeId>%s</volumeId><status>%s</status><startTime>%s</startTime>`+
		`<ownerId>111122223333</ownerId><volumeSize>%d</volumeSize><encrypted>true</encrypted><tagSet>`,
		Esc(s.ID), Esc(s.Volume), Esc(s.State), s.Started.UTC().Format(time.RFC3339), s.SizeGiB)
	WriteTags(b, s.Tags)
	b.WriteString(`</tagSet>`)
}

func (f *EC2) createSnapshot(call Call) Reply {
	id := call.Form.Get("VolumeId")
	v, ok := f.volumes[id]
	if !ok {
		return missingVolume(id)
	}
	f.launched++
	s := &Snapshot{
		ID: fmt.Sprintf("snap-%017x", 0xc0000+f.launched), Volume: id, State: "pending", SizeGiB: v.SizeGiB,
		Started: time.Now(), Tags: SpecTags(call.Form, "snapshot"),
	}
	f.snapshots[s.ID] = s
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<CreateSnapshotResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId>`)
	writeSnapshot(&b, s)
	b.WriteString(`</CreateSnapshotResponse>`)
	return OK(b.String())
}

func (f *EC2) describeSnapshots(call Call) Reply {
	want := Filters(call.Form)
	keys := make([]string, 0, len(f.snapshots))
	for id := range f.snapshots {
		keys = append(keys, id)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<DescribeSnapshotsResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><snapshotSet>`)
	for _, id := range keys {
		s := f.snapshots[id]
		if values, ok := want["snapshot-id"]; ok && !slices.Contains(values, id) {
			continue
		}
		if keys, ok := want["tag-key"]; ok && !hasTagKey(s.Tags, keys) {
			continue
		}
		if !Matches(s.Tags, want) {
			continue
		}
		b.WriteString(`<item>`)
		writeSnapshot(&b, s)
		b.WriteString(`</item>`)
	}
	b.WriteString(`</snapshotSet></DescribeSnapshotsResponse>`)
	return OK(b.String())
}

func (f *EC2) deleteSnapshot(call Call) Reply {
	id := call.Form.Get("SnapshotId")
	if _, ok := f.snapshots[id]; !ok {
		return Error(http.StatusBadRequest, "InvalidSnapshot.NotFound", fmt.Sprintf("The snapshot '%s' does not exist.", id))
	}
	delete(f.snapshots, id)
	return OK(`<DeleteSnapshotResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><return>true</return></DeleteSnapshotResponse>`)
}
