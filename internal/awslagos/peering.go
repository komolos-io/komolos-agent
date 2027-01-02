package awslagos

import (
	"context"
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/komolos-io/komolos-agent/internal/ui"
)

// Source is the old database, when it runs in AWS: enough to find it.
type Source struct {
	IP      string // its private address
	Port    int
	Region  string
	Profile string // empty: the same login
	VPC     string // only when the address is used in several networks
}

// Found is what AWS knows about the source's address.
type Found struct {
	IP      string   `json:"ip"`
	Region  string   `json:"region"`
	Account string   `json:"account"`
	VPC     string   `json:"vpc"`
	Subnet  string   `json:"subnet"`
	Ranges  []string `json:"ranges"`
	Groups  []string `json:"security_groups,omitempty"`
	Peering string   `json:"peering,omitempty"`
}

func (a *Account) sourceLogin() string {
	if a.Source.Profile != "" {
		return a.Source.Profile
	}
	return a.Profile
}

func (a *Account) onSource(ctx context.Context, into any, args ...string) error {
	return a.callAs(ctx, a.sourceLogin(), into, a.Source.Region, args...)
}

func (a *Account) sourceCommand(line string) string {
	return a.commandAs(a.sourceLogin(), a.Source.Region, line)
}

// sourceFault is a refusal on the source's side, said as such.
func (a *Account) sourceFault(err error, right string) Check {
	f := classify(err)
	c := f.check(right)
	switch f.kind {
	case offline:
		c.Value = "AWS in " + a.Source.Region + " did not answer."
	case notAccepted:
		c.Value = "The login for the source is not accepted in " + a.Source.Region + "."
		c.Fix = []string{"Check --source-region, sign in to it again, then check again."}
	case notAllowed:
		c.Value = "The login for the source may not look at this."
		c.Fix = []string{"Ask an admin of the source's AWS account to allow it: " + right}
	}
	return c
}

// peering: can a server in Lagos reach the source, by what AWS has written
// down. It stops at the first step the later ones rest on, and gives all the
// routes and firewall rules that are missing together.
func (a *Account) peering(ctx context.Context) (Check, bool) {
	if a.best == nil {
		return Check{State: "waiting", Mark: ui.Item, Value: "checked once there is a network in Lagos"}, true
	}
	src, c := a.find(ctx)
	if src == nil {
		return c, true
	}
	a.report.Source = src
	ours, _, err := a.ranges(ctx, a.Profile, Region, a.best.VPC)
	if err != nil {
		return classify(err).check("ec2:DescribeVpcs"), true
	}
	theirs, owner, err := a.ranges(ctx, a.sourceLogin(), a.Source.Region, src.VPC)
	if err != nil {
		return a.sourceFault(err, "ec2:DescribeVpcs"), true
	}
	src.Ranges = theirs
	if owner != "" {
		src.Account = owner
	}
	if src.VPC == a.best.VPC {
		return a.openings(ctx, src, "the same network as the source", nil, nil), true
	}

	var rt struct{ RouteTables []routeTable }
	if err := a.onSource(ctx, &rt, "ec2", "describe-route-tables", "--filters", "Name=vpc-id,Values="+src.VPC); err != nil {
		return a.sourceFault(err, "ec2:DescribeRouteTables"), true
	}
	there, back := tableOf(a.tables, a.best.VPC, a.best.ID), tableOf(rt.RouteTables, src.VPC, src.Subnet)
	out, home := routeTo(there, src.IP+"/32"), routeTo(back, a.best.CIDR)
	pcx, c := a.join(ctx, src, ours)
	if pcx == "" {
		if hub(there, out) && hub(back, home) {
			w := a.openings(ctx, src, "both sides send this traffic to a transit gateway or VPN. Komolos can't see past it", nil, nil)
			if w.State == "pass" {
				w = warn(w.Value, "Test it from the destination before a move.")
			}
			return w, true
		}
		return c, true
	}
	src.Peering = pcx

	var missing, fix []string
	if there == nil || back == nil {
		return warn(pcx + " is active, but the routes were not readable: not checked"), true
	}
	if n := rangeOf(src.IP+"/32", theirs); !by(there, out, pcx) {
		missing = append(missing, "the route from Lagos")
		fix = append(fix, a.addRoute(there, n, pcx, func(l string) string { return a.command(Region, l) }, "In Cape Town")...)
	}
	if n := rangeOf(a.best.CIDR, ours); !by(back, home, pcx) {
		missing = append(missing, "the route back")
		fix = append(fix, a.addRoute(back, n, pcx, a.sourceCommand, "On the source's side")...)
	}
	return a.openings(ctx, src, pcx+" is active", missing, fix), true
}

// find looks the source's address up in its region.
func (a *Account) find(ctx context.Context) (*Found, Check) {
	s := a.Source
	filters := []string{"Name=addresses.private-ip-address,Values=" + s.IP}
	if s.VPC != "" {
		filters = append(filters, "Name=vpc-id,Values="+s.VPC)
	}
	var n struct {
		NetworkInterfaces []struct {
			OwnerId, VpcId, SubnetId string                     //nolint:revive
			Groups                   []struct{ GroupId string } //nolint:revive
		}
	}
	if err := a.onSource(ctx, &n, append([]string{"ec2", "describe-network-interfaces", "--filters"}, filters...)...); err != nil {
		return nil, a.sourceFault(err, "ec2:DescribeNetworkInterfaces")
	}
	switch len(n.NetworkInterfaces) {
	case 0:
		return nil, fail("Nothing in "+s.Region+" has the address "+s.IP+" in that account.", "Check --source-ip, --source-region and --source-profile.")
	case 1:
	default:
		var in []string
		for _, v := range n.NetworkInterfaces {
			in = append(in, v.VpcId)
		}
		sort.Strings(in)
		return nil, fail(fmt.Sprintf("%d networks in %s use the address %s.", len(in), s.Region, s.IP), "Say which with --source-vpc: "+strings.Join(in, ", "))
	}
	v := n.NetworkInterfaces[0]
	f := &Found{IP: s.IP, Region: s.Region, Account: v.OwnerId, VPC: v.VpcId, Subnet: v.SubnetId}
	for _, g := range v.Groups {
		f.Groups = append(f.Groups, g.GroupId)
	}
	return f, Check{}
}

// ranges are all the address ranges of a network, and whose it is.
func (a *Account) ranges(ctx context.Context, profile, region, vpc string) (out []string, owner string, err error) {
	type state struct{ State string }
	var v struct {
		Vpcs []struct {
			CidrBlock, OwnerId      string //nolint:revive
			CidrBlockAssociationSet []struct {
				CidrBlock      string
				CidrBlockState state
			}
			Ipv6CidrBlockAssociationSet []struct {
				Ipv6CidrBlock      string
				Ipv6CidrBlockState state
			}
		}
	}
	if err := a.callAs(ctx, profile, &v, region, "ec2", "describe-vpcs", "--vpc-ids", vpc); err != nil {
		return nil, "", err
	}
	if len(v.Vpcs) != 1 {
		return nil, "", fmt.Errorf("AWS did not describe %s", vpc)
	}
	n := v.Vpcs[0]
	if n.CidrBlock != "" {
		out = append(out, n.CidrBlock)
	}
	for _, c := range n.CidrBlockAssociationSet {
		if c.CidrBlock != n.CidrBlock && c.CidrBlockState.State == "associated" {
			out = append(out, c.CidrBlock)
		}
	}
	for _, c := range n.Ipv6CidrBlockAssociationSet {
		if c.Ipv6CidrBlockState.State == "associated" {
			out = append(out, c.Ipv6CidrBlock)
		}
	}
	return out, n.OwnerId, nil
}

// join finds the active peering between the two networks, or says what is
// left to do to have one.
func (a *Account) join(ctx context.Context, src *Found, ours []string) (string, Check) {
	if x, y := clash(ours, src.Ranges); x != "" {
		free := freeNetwork(append(append([]string{}, ours...), src.Ranges...))
		return "", fail("Both networks use the same addresses ("+x+" and "+y+"). AWS can't peer those.",
			"Make another network in Cape Town; "+free+" is free on both sides:",
			a.command(Region, "ec2 create-vpc --cidr-block "+free),
			"Then start this check again with --vpc and the new network's ID.",
			undo+", with that ID:", a.command(Region, "ec2 delete-vpc --vpc-id ID"))
	}
	type end struct{ VpcId string } //nolint:revive
	var p struct {
		VpcPeeringConnections []struct {
			VpcPeeringConnectionId            string //nolint:revive
			RequesterVpcInfo, AccepterVpcInfo end
			Status                            struct{ Code string }
		}
	}
	if err := a.call(ctx, &p, Region, "ec2", "describe-vpc-peering-connections"); err != nil {
		return "", classify(err).check("ec2:DescribeVpcPeeringConnections")
	}
	waiting, accept, coming, used := "", "", "", 0
	for _, v := range p.VpcPeeringConnections {
		from, to := v.RequesterVpcInfo.VpcId, v.AccepterVpcInfo.VpcId
		if v.Status.Code == "active" && (from == a.best.VPC || to == a.best.VPC) {
			used++
		}
		if !(from == a.best.VPC && to == src.VPC || from == src.VPC && to == a.best.VPC) {
			continue
		}
		switch v.Status.Code {
		case "active":
			return v.VpcPeeringConnectionId, Check{}
		case "pending-acceptance":
			waiting, accept = v.VpcPeeringConnectionId, to
		case "initiating-request", "provisioning":
			coming = v.VpcPeeringConnectionId
		}
	}
	switch {
	case waiting != "":
		line := "ec2 accept-vpc-peering-connection --vpc-peering-connection-id " + waiting
		if accept == src.VPC {
			return "", fail(waiting+" waits for a yes from the source's side. It lapses 7 days after it was asked.",
				"An admin of account "+src.Account+" runs this:", a.sourceCommand(line))
		}
		return "", fail(waiting+" waits for your yes. It lapses 7 days after it was asked.", "Say yes to it, then check again:", a.command(Region, line))
	case coming != "":
		return "", fail(coming+" is being made.", "It takes a minute or so. Then check again.")
	}
	if most, err := a.quota(ctx, "vpc", peeringCode); err == nil && used >= int(most) {
		return "", fail(fmt.Sprintf("Not joined to the source, and %s already has all %d peerings it may have.", a.best.VPC, used), a.more(ctx, "vpc", peeringCode, used+1, "")...)
	}
	line := "ec2 create-vpc-peering-connection --vpc-id " + a.best.VPC + " --peer-vpc-id " + src.VPC
	if src.Account != "" && src.Account != a.report.Account {
		line += " --peer-owner-id " + src.Account
	}
	if src.Region != Region {
		line += " --peer-region " + src.Region
	}
	return "", fail("Not joined to the source's network yet.",
		"Ask for a peering, then check again for the next step. Making one is free; AWS charges for what goes over it.",
		a.command(Region, line),
		undo+", with the ID it answers:", a.command(Region, "ec2 delete-vpc-peering-connection --vpc-peering-connection-id ID"))
}

// clash is the first pair of ranges that overlap.
func clash(ours, theirs []string) (string, string) {
	for _, x := range ours {
		for _, y := range theirs {
			if p, q, ok := both(x, y); ok && p.Overlaps(q) {
				return x, y
			}
		}
	}
	return "", ""
}

func both(x, y string) (p, q netip.Prefix, ok bool) {
	p, err1 := netip.ParsePrefix(x)
	q, err2 := netip.ParsePrefix(y)
	return p.Masked(), q.Masked(), err1 == nil && err2 == nil
}

// covers reports whether the range wide holds all of narrow.
func covers(wide, narrow string) bool {
	p, q, ok := both(wide, narrow)
	return ok && p.Bits() <= q.Bits() && p.Overlaps(q)
}

// freeNetwork is a private /16 that none of the ranges touch.
func freeNetwork(taken []string) string {
	for i := 60; i < 60+256; i++ {
		n := fmt.Sprintf("10.%d.0.0/16", i%256)
		if x, _ := clash([]string{n}, taken); x == "" {
			return n
		}
	}
	return "192.168.0.0/16"
}

// rangeOf is the one of a network's ranges that holds target.
func rangeOf(target string, ranges []string) string {
	for _, r := range ranges {
		if covers(r, target) {
			return r
		}
	}
	return target
}

// routeTo is the place in t of the route AWS would pick for target: the
// narrowest that holds it. -1 is none.
func routeTo(t *routeTable, target string) int {
	best, bits := -1, -1
	if t == nil {
		return best
	}
	for i, r := range t.Routes {
		if !covers(r.DestinationCidrBlock, target) {
			continue
		}
		if p, err := netip.ParsePrefix(r.DestinationCidrBlock); err == nil && p.Bits() > bits {
			best, bits = i, p.Bits()
		}
	}
	return best
}

func by(t *routeTable, i int, pcx string) bool {
	return i >= 0 && t.Routes[i].VpcPeeringConnectionId == pcx && t.Routes[i].State != "blackhole"
}

// hub reports whether a route goes to a transit gateway or a VPN.
func hub(t *routeTable, i int) bool {
	return i >= 0 && t.Routes[i].State != "blackhole" && (t.Routes[i].TransitGatewayId != "" || strings.HasPrefix(t.Routes[i].GatewayId, "vgw-"))
}

func (a *Account) addRoute(t *routeTable, to, pcx string, cmd func(string) string, where string) []string {
	args := " --route-table-id " + t.RouteTableId + " --destination-cidr-block " + to
	for _, r := range t.Routes {
		if r.DestinationCidrBlock == to {
			return []string{where + ", point the route for " + to + " at the peering. It goes elsewhere now, so check what uses it first:",
				cmd("ec2 replace-route" + args + " --vpc-peering-connection-id " + pcx)}
		}
	}
	return []string{where + ", add the route:", cmd("ec2 create-route" + args + " --vpc-peering-connection-id " + pcx),
		undo + ":", cmd("ec2 delete-route" + args)}
}

// openings checks the firewalls between Lagos and the source, and ends the
// check with everything that is missing.
func (a *Account) openings(ctx context.Context, src *Found, how string, missing, fix []string) Check {
	port := a.Source.Port
	var unsure []string
	if len(src.Groups) > 0 {
		var g struct{ SecurityGroupRules []groupRule }
		if err := a.onSource(ctx, &g, "ec2", "describe-security-group-rules", "--filters", "Name=group-id,Values="+strings.Join(src.Groups, ",")); err != nil {
			return a.sourceFault(err, "ec2:DescribeSecurityGroupRules")
		}
		if ok, maybe := groupAllows(g.SecurityGroupRules, a.best.CIDR, port); !ok {
			rule := fmt.Sprintf(" --group-id %s --protocol tcp --port %d --cidr %s", src.Groups[0], port, a.best.CIDR)
			say := "On the source's side, let Lagos in:"
			if maybe {
				unsure = append(unsure, "a rule by group or list may open it")
				say = "If it doesn't, let Lagos in on the source's side:"
			} else {
				missing = append(missing, fmt.Sprintf("port %d in the source's security group", port))
			}
			fix = append(fix, say, a.sourceCommand("ec2 authorize-security-group-ingress"+rule), undo+":", a.sourceCommand("ec2 revoke-security-group-ingress"+rule))
		}
	}
	if src.Subnet != a.best.ID {
		for _, side := range []struct {
			name, subnet, other string
			inbound             bool // the connection comes in here
			call                func(any, ...string) error
			cmd                 func(string) string
		}{
			{"Lagos's network ACL", a.best.ID, src.IP + "/32", false,
				func(into any, args ...string) error { return a.call(ctx, into, Region, args...) }, func(l string) string { return a.command(Region, l) }},
			{"the source's network ACL", src.Subnet, a.best.CIDR, true,
				func(into any, args ...string) error { return a.onSource(ctx, into, args...) }, a.sourceCommand},
		} {
			var n struct {
				NetworkAcls []struct {
					NetworkAclId string //nolint:revive
					Entries      []aclEntry
				}
			}
			err := side.call(&n, "ec2", "describe-network-acls", "--filters", "Name=association.subnet-id,Values="+side.subnet)
			if err != nil || len(n.NetworkAcls) != 1 {
				unsure = append(unsure, side.name+" was not readable")
				continue
			}
			acl := n.NetworkAcls[0]
			// It keeps no memory of a connection: the answers need a rule too.
			for _, way := range []struct {
				egress   bool
				from, to int
			}{{!side.inbound, port, port}, {side.inbound, 1024, 65535}} {
				verdict := aclAllows(acl.Entries, way.egress, side.other, way.from, way.to)
				if verdict == yes {
					continue
				}
				dir := "--ingress"
				if way.egress {
					dir = "--egress"
				}
				what := fmt.Sprintf("%s for ports %d to %d, %s", side.name, way.from, way.to, strings.TrimPrefix(dir, "--"))
				if way.from == way.to {
					what = fmt.Sprintf("%s for port %d, %s", side.name, way.from, strings.TrimPrefix(dir, "--"))
				}
				if verdict == partly {
					unsure = append(unsure, what+" is open only in part")
					continue
				}
				missing = append(missing, what)
				if num := freeRule(acl.Entries, way.egress); num > 0 {
					rule := fmt.Sprintf(" --network-acl-id %s %s --rule-number %d", acl.NetworkAclId, dir, num)
					fix = append(fix, "Open "+what+":",
						side.cmd(fmt.Sprintf("ec2 create-network-acl-entry%s --protocol 6 --port-range From=%d,To=%d --cidr-block %s --rule-action allow", rule, way.from, way.to, side.other)),
						undo+":", side.cmd("ec2 delete-network-acl-entry"+rule))
				} else {
					fix = append(fix, "Open "+what+" in "+acl.NetworkAclId+", before the rule that closes it.")
				}
			}
		}
	}
	switch {
	case len(missing) > 0:
		return fail(how+", but missing: "+strings.Join(append(missing, unsure...), "; ")+".", fix...)
	case len(unsure) > 0:
		return warn(how+". Not sure: "+strings.Join(unsure, "; ")+".", fix...)
	}
	return pass(fmt.Sprintf("%s. Routes and firewalls allow port %d; not connected to yet", how, port))
}

type groupRule struct {
	IsEgress            bool
	IpProtocol          string //nolint:revive
	FromPort, ToPort    int
	CidrIpv4            string
	PrefixListId        string                    //nolint:revive
	ReferencedGroupInfo *struct{ GroupId string } //nolint:revive
}

// groupAllows reports whether a rule lets all of from in on port, or whether
// one that names a group or a list might.
func groupAllows(rules []groupRule, from string, port int) (ok, maybe bool) {
	for _, r := range rules {
		if r.IsEgress || r.IpProtocol != "-1" && (r.IpProtocol != "tcp" || port < r.FromPort || port > r.ToPort) {
			continue
		}
		if r.CidrIpv4 != "" && covers(r.CidrIpv4, from) {
			return true, false
		}
		maybe = maybe || r.PrefixListId != "" || r.ReferencedGroupInfo != nil
	}
	return false, maybe
}

type aclEntry struct {
	RuleNumber           int
	Protocol, RuleAction string
	Egress               bool
	CidrBlock            string
	PortRange            *struct{ From, To int }
}

type answer int

const (
	no answer = iota
	partly
	yes
)

// aclAllows walks the rules in AWS's order: the first that fits decides.
func aclAllows(entries []aclEntry, egress bool, other string, from, to int) answer {
	rules := append([]aclEntry{}, entries...)
	sort.SliceStable(rules, func(i, j int) bool { return rules[i].RuleNumber < rules[j].RuleNumber })
	some := false
	for _, r := range rules {
		if r.Egress != egress || r.Protocol != "-1" && r.Protocol != "6" {
			continue
		}
		p, q, ok := both(r.CidrBlock, other)
		if !ok || !p.Overlaps(q) {
			continue
		}
		whole := covers(r.CidrBlock, other)
		if r.Protocol == "6" && r.PortRange != nil {
			if r.PortRange.To < from || r.PortRange.From > to {
				continue
			}
			whole = whole && r.PortRange.From <= from && r.PortRange.To >= to
		}
		allow := r.RuleAction == "allow"
		switch {
		case whole && allow && !some:
			return yes
		case whole && !some:
			return no
		case whole:
			return partly
		}
		some = true
	}
	if some {
		return partly
	}
	return no
}

// freeRule is a number before every other rule that way, or 0.
func freeRule(entries []aclEntry, egress bool) int {
	low := 101
	for _, e := range entries {
		if e.Egress == egress {
			low = min(low, e.RuleNumber)
		}
	}
	return low - 1
}
