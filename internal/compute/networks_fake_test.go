package compute_test

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
)

// fakeVPCs is the network side of one EC2 region, us-east-2, on the
// emulator: VPCs, subnets, internet gateways, route tables, security groups
// and gateway endpoints, changed by the calls ensureNetwork and
// deleteNetwork make and read back with the filters they send. Its answers
// and errors follow TestRealEC2Network's wire log, recorded from EC2
// us-east-2 in account 534742592531 on 2026-10-17: CreateVpc makes the main
// route table and the default group with it, CreateSubnet leaves
// mapPublicIpOnLaunch false, each delete of a missing resource answers its
// *.NotFound code, DeleteVpcEndpoints reports a missing endpoint as an
// unsuccessful item instead of an error, and DeleteVpc answers
// DependencyViolation while anything is left in the VPC.
type fakeVPCs struct {
	mu        sync.Mutex
	next      int
	vpcs      map[string]*fakeVPC
	subnets   map[string]*fakeSubnet
	gateways  map[string]*fakeGateway
	tables    map[string]*fakeTable
	groups    map[string]*fakeGroup
	endpoints map[string]*fakeEndpoint
	held      map[string]bool
	lose      string
}

type fakeVPC struct {
	ID, CIDR                 string
	DNSSupport, DNSHostnames bool
	Tags                     map[string]string
}

type fakeSubnet struct {
	ID, VPC, Zone, ZoneID, CIDR string
	Public                      bool
	Tags                        map[string]string
}

type fakeGateway struct {
	ID   string
	VPC  string
	Tags map[string]string
}

type fakeTable struct {
	ID, VPC string
	Main    bool
	Routes  map[string]string
	Subnets []string
	Tags    map[string]string
}

type fakeGroup struct {
	ID, VPC, Name string
	Peers         map[string][]string
	Tags          map[string]string
}

type fakeEndpoint struct {
	ID, VPC, Service string
	Tables           []string
	Tags             map[string]string
}

// fakeZones are us-east-2's availability zones and zone ids as
// DescribeAvailabilityZones listed them.
func fakeZones() [][2]string {
	return [][2]string{{"us-east-2a", "use2-az1"}, {"us-east-2b", "use2-az2"}, {"us-east-2c", "use2-az3"}}
}

const ec2NS = `xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"`

func newFakeVPCs(e *ec2fake.Emulator) *fakeVPCs {
	f := &fakeVPCs{
		vpcs: map[string]*fakeVPC{}, subnets: map[string]*fakeSubnet{}, gateways: map[string]*fakeGateway{},
		tables: map[string]*fakeTable{}, groups: map[string]*fakeGroup{}, endpoints: map[string]*fakeEndpoint{},
		held: map[string]bool{},
	}
	for action, h := range map[string]func(ec2fake.Call) ec2fake.Reply{
		"DescribeVpcs": f.describeVpcs, "CreateVpc": f.createVpc, "ModifyVpcAttribute": f.modifyVpcAttribute, "DeleteVpc": f.deleteVpc,
		"DescribeInternetGateways": f.describeGateways, "CreateInternetGateway": f.createGateway,
		"AttachInternetGateway": f.attachGateway, "DetachInternetGateway": f.detachGateway, "DeleteInternetGateway": f.deleteGateway,
		"DescribeRouteTables": f.describeTables, "CreateRouteTable": f.createTable, "CreateRoute": f.createRoute,
		"AssociateRouteTable": f.associate, "DeleteRouteTable": f.deleteTable,
		"DescribeAvailabilityZones": f.describeZones, "DescribeSubnets": f.describeSubnets, "CreateSubnet": f.createSubnet,
		"ModifySubnetAttribute": f.modifySubnetAttribute, "DeleteSubnet": f.deleteSubnet,
		"DescribeSecurityGroups": f.describeGroups, "CreateSecurityGroup": f.createGroup,
		"AuthorizeSecurityGroupIngress": f.authorize, "DeleteSecurityGroup": f.deleteGroup,
		"DescribeVpcEndpoints": f.describeEndpoints, "CreateVpcEndpoint": f.createEndpoint, "DeleteVpcEndpoints": f.deleteEndpoints,
	} {
		e.On(action, func(call ec2fake.Call) ec2fake.Reply {
			f.mu.Lock()
			defer f.mu.Unlock()
			reply := h(call)
			if f.lose == call.Action {
				f.lose = ""
				return dropped()
			}
			return reply
		})
	}
	return f
}

func (f *fakeVPCs) with(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeVPCs) id(prefix string) string {
	f.next++
	return fmt.Sprintf("%s-%017x", prefix, f.next)
}

func reply(action, inner string) ec2fake.Reply {
	return ec2fake.OK(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<%[1]sResponse %[2]s><requestId>req-0000</requestId>%[3]s</%[1]sResponse>`, action, ec2NS, inner))
}

func done(action string) ec2fake.Reply { return reply(action, `<return>true</return>`) }

func tagSet(tags map[string]string) string {
	var b strings.Builder
	b.WriteString(`<tagSet>`)
	ec2fake.WriteTags(&b, tags)
	b.WriteString(`</tagSet>`)
	return b.String()
}

func pass(want map[string][]string, name, value string) bool {
	v, ok := want[name]
	return !ok || slices.Contains(v, value)
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

func notFound(code, what, id string) ec2fake.Reply {
	return ec2fake.Error(http.StatusBadRequest, code, fmt.Sprintf("The %s '%s' does not exist", what, id))
}

func dependencyViolation(what, id string) ec2fake.Reply {
	return ec2fake.Error(http.StatusBadRequest, "DependencyViolation", fmt.Sprintf("The %s '%s' has dependencies and cannot be deleted.", what, id))
}

func (f *fakeVPCs) vpcXML(v *fakeVPC) string {
	return fmt.Sprintf(`<vpcId>%s</vpcId><ownerId>534742592531</ownerId><state>available</state><cidrBlock>%s</cidrBlock>%s<instanceTenancy>default</instanceTenancy><isDefault>false</isDefault>`,
		ec2fake.Esc(v.ID), ec2fake.Esc(v.CIDR), tagSet(v.Tags))
}

func (f *fakeVPCs) describeVpcs(call ec2fake.Call) ec2fake.Reply {
	want := ec2fake.Filters(call.Form)
	var b strings.Builder
	for _, id := range sortedKeys(f.vpcs) {
		if v := f.vpcs[id]; ec2fake.Matches(v.Tags, want) {
			b.WriteString(`<item>` + f.vpcXML(v) + `</item>`)
		}
	}
	return reply("DescribeVpcs", `<vpcSet>`+b.String()+`</vpcSet>`)
}

func (f *fakeVPCs) createVpc(call ec2fake.Call) ec2fake.Reply {
	v := &fakeVPC{ID: f.id("vpc"), CIDR: call.Form.Get("CidrBlock"), DNSSupport: true, Tags: ec2fake.SpecTags(call.Form, "vpc")}
	f.vpcs[v.ID] = v
	main := f.id("rtb")
	f.tables[main] = &fakeTable{ID: main, VPC: v.ID, Main: true, Routes: map[string]string{v.CIDR: "local"}}
	group := f.id("sg")
	f.groups[group] = &fakeGroup{ID: group, VPC: v.ID, Name: "default"}
	return reply("CreateVpc", `<vpc>`+strings.Replace(f.vpcXML(v), "available", "pending", 1)+`</vpc>`)
}

func (f *fakeVPCs) modifyVpcAttribute(call ec2fake.Call) ec2fake.Reply {
	v, ok := f.vpcs[call.Form.Get("VpcId")]
	if !ok {
		return notFound("InvalidVpcID.NotFound", "vpc ID", call.Form.Get("VpcId"))
	}
	if s := call.Form.Get("EnableDnsSupport.Value"); s != "" {
		v.DNSSupport = s == "true"
	}
	if s := call.Form.Get("EnableDnsHostnames.Value"); s != "" {
		v.DNSHostnames = s == "true"
	}
	return done("ModifyVpcAttribute")
}

func (f *fakeVPCs) deleteVpc(call ec2fake.Call) ec2fake.Reply {
	id := call.Form.Get("VpcId")
	if _, ok := f.vpcs[id]; !ok {
		return notFound("InvalidVpcID.NotFound", "vpc ID", id)
	}
	for _, s := range f.subnets {
		if s.VPC == id {
			return dependencyViolation("vpc", id)
		}
	}
	for _, g := range f.gateways {
		if g.VPC == id {
			return dependencyViolation("vpc", id)
		}
	}
	for _, t := range f.tables {
		if t.VPC == id && !t.Main {
			return dependencyViolation("vpc", id)
		}
	}
	for _, g := range f.groups {
		if g.VPC == id && g.Name != "default" {
			return dependencyViolation("vpc", id)
		}
	}
	for _, e := range f.endpoints {
		if e.VPC == id {
			return dependencyViolation("vpc", id)
		}
	}
	maps.DeleteFunc(f.tables, func(_ string, t *fakeTable) bool { return t.VPC == id })
	maps.DeleteFunc(f.groups, func(_ string, g *fakeGroup) bool { return g.VPC == id })
	delete(f.vpcs, id)
	return done("DeleteVpc")
}

func (f *fakeVPCs) gatewayXML(g *fakeGateway) string {
	attachments := `<attachmentSet/>`
	if g.VPC != "" {
		attachments = fmt.Sprintf(`<attachmentSet><item><vpcId>%s</vpcId><state>available</state></item></attachmentSet>`, ec2fake.Esc(g.VPC))
	}
	return fmt.Sprintf(`<internetGatewayId>%s</internetGatewayId><ownerId>534742592531</ownerId>%s%s`, ec2fake.Esc(g.ID), attachments, tagSet(g.Tags))
}

func (f *fakeVPCs) describeGateways(call ec2fake.Call) ec2fake.Reply {
	want := ec2fake.Filters(call.Form)
	var b strings.Builder
	for _, id := range sortedKeys(f.gateways) {
		g := f.gateways[id]
		if v, ok := want["attachment.vpc-id"]; (ok && !slices.Contains(v, g.VPC)) || !ec2fake.Matches(g.Tags, want) {
			continue
		}
		b.WriteString(`<item>` + f.gatewayXML(g) + `</item>`)
	}
	return reply("DescribeInternetGateways", `<internetGatewaySet>`+b.String()+`</internetGatewaySet>`)
}

func (f *fakeVPCs) createGateway(call ec2fake.Call) ec2fake.Reply {
	g := &fakeGateway{ID: f.id("igw"), Tags: ec2fake.SpecTags(call.Form, "internet-gateway")}
	f.gateways[g.ID] = g
	return reply("CreateInternetGateway", `<internetGateway>`+f.gatewayXML(g)+`</internetGateway>`)
}

func (f *fakeVPCs) attachGateway(call ec2fake.Call) ec2fake.Reply {
	g, ok := f.gateways[call.Form.Get("InternetGatewayId")]
	if !ok {
		return notFound("InvalidInternetGatewayID.NotFound", "internetGateway ID", call.Form.Get("InternetGatewayId"))
	}
	g.VPC = call.Form.Get("VpcId")
	return done("AttachInternetGateway")
}

func (f *fakeVPCs) detachGateway(call ec2fake.Call) ec2fake.Reply {
	g, ok := f.gateways[call.Form.Get("InternetGatewayId")]
	if !ok {
		return notFound("InvalidInternetGatewayID.NotFound", "internetGateway ID", call.Form.Get("InternetGatewayId"))
	}
	g.VPC = ""
	return done("DetachInternetGateway")
}

func (f *fakeVPCs) deleteGateway(call ec2fake.Call) ec2fake.Reply {
	id := call.Form.Get("InternetGatewayId")
	if _, ok := f.gateways[id]; !ok {
		return notFound("InvalidInternetGatewayID.NotFound", "internetGateway ID", id)
	}
	delete(f.gateways, id)
	return done("DeleteInternetGateway")
}

func (f *fakeVPCs) tableXML(t *fakeTable) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<routeTableId>%s</routeTableId><vpcId>%s</vpcId><ownerId>534742592531</ownerId><routeSet>`, ec2fake.Esc(t.ID), ec2fake.Esc(t.VPC))
	for _, dest := range sortedKeys(t.Routes) {
		field := "destinationCidrBlock"
		if strings.HasPrefix(dest, "pl-") {
			field = "destinationPrefixListId"
		}
		fmt.Fprintf(&b, `<item><%[1]s>%[2]s</%[1]s><gatewayId>%[3]s</gatewayId><state>active</state></item>`, field, ec2fake.Esc(dest), ec2fake.Esc(t.Routes[dest]))
	}
	b.WriteString(`</routeSet><associationSet>`)
	if t.Main {
		fmt.Fprintf(&b, `<item><routeTableAssociationId>rtbassoc-main%s</routeTableAssociationId><routeTableId>%s</routeTableId><main>true</main></item>`, ec2fake.Esc(t.ID), ec2fake.Esc(t.ID))
	}
	for _, s := range t.Subnets {
		fmt.Fprintf(&b, `<item><routeTableAssociationId>rtbassoc-%s</routeTableAssociationId><routeTableId>%s</routeTableId><subnetId>%s</subnetId><main>false</main></item>`, ec2fake.Esc(s), ec2fake.Esc(t.ID), ec2fake.Esc(s))
	}
	b.WriteString(`</associationSet>` + tagSet(t.Tags))
	return b.String()
}

func (f *fakeVPCs) describeTables(call ec2fake.Call) ec2fake.Reply {
	want := ec2fake.Filters(call.Form)
	var b strings.Builder
	for _, id := range sortedKeys(f.tables) {
		if t := f.tables[id]; pass(want, "vpc-id", t.VPC) && ec2fake.Matches(t.Tags, want) {
			b.WriteString(`<item>` + f.tableXML(t) + `</item>`)
		}
	}
	return reply("DescribeRouteTables", `<routeTableSet>`+b.String()+`</routeTableSet>`)
}

func (f *fakeVPCs) createTable(call ec2fake.Call) ec2fake.Reply {
	v, ok := f.vpcs[call.Form.Get("VpcId")]
	if !ok {
		return notFound("InvalidVpcID.NotFound", "vpc ID", call.Form.Get("VpcId"))
	}
	t := &fakeTable{ID: f.id("rtb"), VPC: v.ID, Routes: map[string]string{v.CIDR: "local"}, Tags: ec2fake.SpecTags(call.Form, "route-table")}
	f.tables[t.ID] = t
	return reply("CreateRouteTable", `<routeTable>`+f.tableXML(t)+`</routeTable>`)
}

func (f *fakeVPCs) createRoute(call ec2fake.Call) ec2fake.Reply {
	t, ok := f.tables[call.Form.Get("RouteTableId")]
	if !ok {
		return notFound("InvalidRouteTableID.NotFound", "routeTable ID", call.Form.Get("RouteTableId"))
	}
	t.Routes[call.Form.Get("DestinationCidrBlock")] = call.Form.Get("GatewayId")
	return done("CreateRoute")
}

func (f *fakeVPCs) associate(call ec2fake.Call) ec2fake.Reply {
	t, ok := f.tables[call.Form.Get("RouteTableId")]
	if !ok {
		return notFound("InvalidRouteTableID.NotFound", "routeTable ID", call.Form.Get("RouteTableId"))
	}
	subnet := call.Form.Get("SubnetId")
	t.Subnets = append(t.Subnets, subnet)
	return reply("AssociateRouteTable", fmt.Sprintf(`<associationId>rtbassoc-%s</associationId><associationState><state>associated</state></associationState>`, ec2fake.Esc(subnet)))
}

func (f *fakeVPCs) deleteTable(call ec2fake.Call) ec2fake.Reply {
	id := call.Form.Get("RouteTableId")
	if _, ok := f.tables[id]; !ok {
		return notFound("InvalidRouteTableID.NotFound", "routeTable ID", id)
	}
	delete(f.tables, id)
	return done("DeleteRouteTable")
}

func (f *fakeVPCs) describeZones(ec2fake.Call) ec2fake.Reply {
	var b strings.Builder
	for _, z := range fakeZones() {
		fmt.Fprintf(&b, `<item><zoneName>%s</zoneName><zoneId>%s</zoneId><zoneState>available</zoneState><regionName>us-east-2</regionName><zoneType>availability-zone</zoneType></item>`, z[0], z[1])
	}
	return reply("DescribeAvailabilityZones", `<availabilityZoneInfo>`+b.String()+`</availabilityZoneInfo>`)
}

func (f *fakeVPCs) subnetXML(s *fakeSubnet) string {
	return fmt.Sprintf(`<subnetId>%s</subnetId><state>available</state><vpcId>%s</vpcId><cidrBlock>%s</cidrBlock><availabilityZone>%s</availabilityZone>`+
		`<availabilityZoneId>%s</availabilityZoneId><defaultForAz>false</defaultForAz><mapPublicIpOnLaunch>%t</mapPublicIpOnLaunch>%s`,
		ec2fake.Esc(s.ID), ec2fake.Esc(s.VPC), ec2fake.Esc(s.CIDR), ec2fake.Esc(s.Zone), ec2fake.Esc(s.ZoneID), s.Public, tagSet(s.Tags))
}

func (f *fakeVPCs) describeSubnets(call ec2fake.Call) ec2fake.Reply {
	want := ec2fake.Filters(call.Form)
	var b strings.Builder
	for _, id := range sortedKeys(f.subnets) {
		if s := f.subnets[id]; pass(want, "vpc-id", s.VPC) && ec2fake.Matches(s.Tags, want) {
			b.WriteString(`<item>` + f.subnetXML(s) + `</item>`)
		}
	}
	return reply("DescribeSubnets", `<subnetSet>`+b.String()+`</subnetSet>`)
}

func (f *fakeVPCs) createSubnet(call ec2fake.Call) ec2fake.Reply {
	zone := call.Form.Get("AvailabilityZone")
	s := &fakeSubnet{ID: f.id("subnet"), VPC: call.Form.Get("VpcId"), Zone: zone, CIDR: call.Form.Get("CidrBlock"), Tags: ec2fake.SpecTags(call.Form, "subnet")}
	for _, z := range fakeZones() {
		if z[0] == zone {
			s.ZoneID = z[1]
		}
	}
	f.subnets[s.ID] = s
	return reply("CreateSubnet", `<subnet>`+f.subnetXML(s)+`</subnet>`)
}

func (f *fakeVPCs) modifySubnetAttribute(call ec2fake.Call) ec2fake.Reply {
	s, ok := f.subnets[call.Form.Get("SubnetId")]
	if !ok {
		return notFound("InvalidSubnetID.NotFound", "subnet ID", call.Form.Get("SubnetId"))
	}
	s.Public = call.Form.Get("MapPublicIpOnLaunch.Value") == "true"
	return done("ModifySubnetAttribute")
}

// deleteSubnet refuses a held subnet with the DependencyViolation code
// DeleteVpc answered in the recording.
func (f *fakeVPCs) deleteSubnet(call ec2fake.Call) ec2fake.Reply {
	id := call.Form.Get("SubnetId")
	if _, ok := f.subnets[id]; !ok {
		return notFound("InvalidSubnetID.NotFound", "subnet ID", id)
	}
	if f.held[id] {
		return dependencyViolation("subnet", id)
	}
	delete(f.subnets, id)
	for _, t := range f.tables {
		t.Subnets = slices.DeleteFunc(t.Subnets, func(s string) bool { return s == id })
	}
	return done("DeleteSubnet")
}

func (f *fakeVPCs) describeGroups(call ec2fake.Call) ec2fake.Reply {
	want := ec2fake.Filters(call.Form)
	var b strings.Builder
	for _, id := range sortedKeys(f.groups) {
		g := f.groups[id]
		if !pass(want, "vpc-id", g.VPC) || !pass(want, "group-name", g.Name) || !ec2fake.Matches(g.Tags, want) {
			continue
		}
		fmt.Fprintf(&b, `<item><ownerId>534742592531</ownerId><groupId>%s</groupId><groupName>%s</groupName><vpcId>%s</vpcId><ipPermissions>`, ec2fake.Esc(g.ID), ec2fake.Esc(g.Name), ec2fake.Esc(g.VPC))
		for _, port := range sortedKeys(g.Peers) {
			fmt.Fprintf(&b, `<item><ipProtocol>tcp</ipProtocol><fromPort>%s</fromPort><toPort>%s</toPort><groups>`, port, port)
			for _, p := range g.Peers[port] {
				fmt.Fprintf(&b, `<item><userId>534742592531</userId><groupId>%s</groupId></item>`, ec2fake.Esc(p))
			}
			b.WriteString(`</groups><ipRanges/></item>`)
		}
		b.WriteString(`</ipPermissions><ipPermissionsEgress><item><ipProtocol>-1</ipProtocol><groups/><ipRanges><item><cidrIp>0.0.0.0/0</cidrIp></item></ipRanges></item></ipPermissionsEgress>` +
			tagSet(g.Tags) + `</item>`)
	}
	return reply("DescribeSecurityGroups", `<securityGroupInfo>`+b.String()+`</securityGroupInfo>`)
}

func (f *fakeVPCs) createGroup(call ec2fake.Call) ec2fake.Reply {
	g := &fakeGroup{ID: f.id("sg"), VPC: call.Form.Get("VpcId"), Name: call.Form.Get("GroupName"), Tags: ec2fake.SpecTags(call.Form, "security-group")}
	f.groups[g.ID] = g
	return reply("CreateSecurityGroup", fmt.Sprintf(`<return>true</return><groupId>%s</groupId>%s`, ec2fake.Esc(g.ID), tagSet(g.Tags)))
}

func (f *fakeVPCs) authorize(call ec2fake.Call) ec2fake.Reply {
	g, ok := f.groups[call.Form.Get("GroupId")]
	if !ok {
		return notFound("InvalidGroup.NotFound", "security group", call.Form.Get("GroupId"))
	}
	for i := 1; call.Form.Get(fmt.Sprintf("IpPermissions.%d.IpProtocol", i)) == "tcp"; i++ {
		port := call.Form.Get(fmt.Sprintf("IpPermissions.%d.FromPort", i))
		for n := 1; call.Form.Has(fmt.Sprintf("IpPermissions.%d.Groups.%d.GroupId", i, n)); n++ {
			peer := call.Form.Get(fmt.Sprintf("IpPermissions.%d.Groups.%d.GroupId", i, n))
			if slices.Contains(g.Peers[port], peer) {
				return ec2fake.Error(http.StatusBadRequest, "InvalidPermission.Duplicate", "the specified rule already exists")
			}
			if g.Peers == nil {
				g.Peers = map[string][]string{}
			}
			g.Peers[port] = append(g.Peers[port], peer)
		}
	}
	return reply("AuthorizeSecurityGroupIngress", `<return>true</return>`)
}

func (f *fakeVPCs) deleteGroup(call ec2fake.Call) ec2fake.Reply {
	id := call.Form.Get("GroupId")
	if _, ok := f.groups[id]; !ok {
		return notFound("InvalidGroup.NotFound", "security group", id)
	}
	delete(f.groups, id)
	return reply("DeleteSecurityGroup", fmt.Sprintf(`<groupId>%s</groupId><return>true</return>`, ec2fake.Esc(id)))
}

func (f *fakeVPCs) endpointXML(e *fakeEndpoint) string {
	var b strings.Builder
	b.WriteString(`<routeTableIdSet>`)
	for _, t := range e.Tables {
		fmt.Fprintf(&b, `<item>%s</item>`, ec2fake.Esc(t))
	}
	return fmt.Sprintf(`%s</routeTableIdSet><serviceName>%s</serviceName><state>available</state>%s<vpcEndpointId>%s</vpcEndpointId><vpcEndpointType>Gateway</vpcEndpointType><vpcId>%s</vpcId>`,
		b.String(), ec2fake.Esc(e.Service), tagSet(e.Tags), ec2fake.Esc(e.ID), ec2fake.Esc(e.VPC))
}

func (f *fakeVPCs) describeEndpoints(call ec2fake.Call) ec2fake.Reply {
	want := ec2fake.Filters(call.Form)
	var b strings.Builder
	for _, id := range sortedKeys(f.endpoints) {
		e := f.endpoints[id]
		if pass(want, "vpc-id", e.VPC) && pass(want, "service-name", e.Service) && pass(want, "vpc-endpoint-type", "Gateway") && ec2fake.Matches(e.Tags, want) {
			b.WriteString(`<item>` + f.endpointXML(e) + `</item>`)
		}
	}
	return reply("DescribeVpcEndpoints", `<vpcEndpointSet>`+b.String()+`</vpcEndpointSet>`)
}

func (f *fakeVPCs) createEndpoint(call ec2fake.Call) ec2fake.Reply {
	e := &fakeEndpoint{
		ID: f.id("vpce"), VPC: call.Form.Get("VpcId"), Service: call.Form.Get("ServiceName"),
		Tables: ec2fake.List(call.Form, "RouteTableId"), Tags: ec2fake.SpecTags(call.Form, "vpc-endpoint"),
	}
	f.endpoints[e.ID] = e
	for _, t := range e.Tables {
		f.tables[t].Routes["pl-7ba54012"] = e.ID
	}
	return reply("CreateVpcEndpoint", `<vpcEndpoint>`+f.endpointXML(e)+`</vpcEndpoint>`)
}

func (f *fakeVPCs) deleteEndpoints(call ec2fake.Call) ec2fake.Reply {
	var b strings.Builder
	for _, id := range ec2fake.List(call.Form, "VpcEndpointId") {
		e, ok := f.endpoints[id]
		if !ok {
			fmt.Fprintf(&b, `<item><error><code>InvalidVpcEndpoint.NotFound</code><message>user 534742592531 does not own a resource %s</message></error><resourceId>%s</resourceId></item>`, ec2fake.Esc(id), ec2fake.Esc(id))
			continue
		}
		for _, t := range e.Tables {
			if table, ok := f.tables[t]; ok {
				delete(table.Routes, "pl-7ba54012")
			}
		}
		delete(f.endpoints, id)
	}
	if b.Len() == 0 {
		return reply("DeleteVpcEndpoints", `<unsuccessful/>`)
	}
	return reply("DeleteVpcEndpoints", `<unsuccessful>`+b.String()+`</unsuccessful>`)
}
