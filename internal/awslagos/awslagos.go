// Package awslagos checks whether an AWS account is set up to run servers in
// Lagos. AWS calls Lagos a Local Zone: servers and disks in Lagos, managed
// from the Cape Town region. Both are off in a new account.
//
// Every call is one of AWS's own "describe" or "get" commands, run through
// the aws command line with the login already on this machine. Nothing is
// created, changed or paid for, and no key is read or stored.
package awslagos

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/komolos-io/komolos-agent/internal/redact"
	"github.com/komolos-io/komolos-agent/internal/sessions"
	"github.com/komolos-io/komolos-agent/internal/ui"
)

const (
	// Region is Cape Town, which Lagos belongs to.
	Region = "af-south-1"
	// Group is the name Lagos is turned on by.
	Group = "af-south-1-los-1"
	// home is a region every account has, for calls that must work before
	// Cape Town is on.
	home = "us-east-1"

	quotaCode = "L-1216C47A" // "Running On-Demand Standard (A, C, D, H, I, M, R, T, Z) instances"

	// fewCPUs is where the account's limit starts to get in the way of a
	// move: two servers of 4 CPUs.
	fewCPUs = 8

	install    = "https://docs.aws.amazon.com/cli/latest/userguide/getting-started-install.html"
	installWin = "msiexec.exe /i https://awscli.amazonaws.com/AWSCLIV2.msi"
)

// Check is one thing looked at.
type Check struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Mark  ui.Mark `json:"-"`
	State string  `json:"result"` // "pass", "warn", "fail", "waiting"
	Value string  `json:"value"`
	// Fix is what to do, one line each. A line that starts with two spaces
	// is a command to copy.
	Fix []string `json:"fix,omitempty"`
	// Undo takes the fix back. It is for the report; the screen points there.
	Undo []string `json:"undo,omitempty"`
	// Raw is AWS's own words, when it refused.
	Raw string `json:"error,omitempty"`
}

// Subnet is a network in Lagos.
type Subnet struct {
	ID   string `json:"id"`
	VPC  string `json:"vpc"`
	CIDR string `json:"cidr"`
	Free int    `json:"free_addresses"`
	// Out is how it reaches the outside: "internet", "nat", "private" or "".
	Out string `json:"out,omitempty"`
}

// Report is one run.
type Report struct {
	Schema    int       `json:"schema"`
	CheckedAt time.Time `json:"checked_at"`
	Login     string    `json:"login,omitempty"`
	Account   string    `json:"account,omitempty"`
	Identity  string    `json:"identity,omitempty"`
	Checks    []Check   `json:"checks"`
	Zones     []string  `json:"zones,omitempty"`
	Sizes     []string  `json:"server_sizes,omitempty"`
	Subnets   []Subnet  `json:"subnets,omitempty"`
	// Source is where the old database was found, when it is in AWS.
	Source *Found `json:"source,omitempty"`
	// MayNot is what this login may not do itself to prepare the account.
	MayNot   []string `json:"may_not,omitempty"`
	Commands []string `json:"commands"`
	// SignIn is AWS's own command that signs in, when that is what is
	// missing. It runs in the terminal; komolos never sees what is typed.
	SignIn []string `json:"-"`
}

// Ready reports whether servers can be started in Lagos now.
func (r *Report) Ready() bool {
	for _, c := range r.Checks {
		if c.State == "fail" || c.State == "waiting" {
			return false
		}
	}
	return len(r.Checks) > 0
}

// Count is how many checks ended in state.
func (r *Report) Count(state string) int {
	n := 0
	for _, c := range r.Checks {
		if c.State == state {
			n++
		}
	}
	return n
}

// Verdict is the report in one line. It names what failed, so the line
// says it even when the failed check has gone by on the screen.
func (r *Report) Verdict() string {
	var failed []string
	for _, c := range r.Checks {
		if c.State == "fail" {
			failed = append(failed, c.Name)
		}
	}
	switch n := len(failed); {
	case n == 1 && r.Count("waiting") > 0:
		return "Not ready yet. 1 thing to do: " + failed[0] + ". Then check again for the rest."
	case n == 1:
		return "Not ready yet. 1 thing to do: " + failed[0] + "."
	case n > 1:
		return fmt.Sprintf("Not ready yet. %d things to do: %s.", n, strings.Join(failed, ", "))
	case r.Count("warn") > 0:
		return "Ready for servers in Lagos. Look at the marked lines first."
	}
	return "Ready for servers in Lagos."
}

// Watcher sees each check as it starts and ends.
type Watcher interface {
	Start(name string) (stop func())
	Result(Check)
}

// Account is one AWS login, checked through the aws command line.
type Account struct {
	Env sessions.Env
	// Profile is the aws profile; empty uses what aws itself would.
	Profile string
	// SignIn is the command that signs this login in again, if known.
	SignIn []string
	// Login is whether this machine's aws has "aws login", the browser
	// sign-in: it is offered when no other way is known.
	Login   bool
	Timeout time.Duration

	// VPC is the network in Cape Town to use; empty takes the best one.
	VPC string
	// CPUs and DiskGB are what the move needs in Lagos; 0 when not said.
	// DiskGB is in GiB, as AWS counts disks.
	CPUs, DiskGB int
	// Source is the old database, when it runs in AWS too.
	Source *Source

	report *Report
	best   *Subnet      // the network in Lagos a server would go in
	tables []routeTable // Cape Town's
}

// Run makes the checks in order, and stops where the next ones could not
// mean anything.
func (a *Account) Run(ctx context.Context, w Watcher) (*Report, error) {
	r := &Report{Schema: 1, CheckedAt: a.Env.Now().Truncate(time.Second), Login: a.Profile}
	a.report = r
	a.best, a.tables = nil, nil
	type step struct {
		name string
		run  func(context.Context) (Check, bool)
	}
	steps := []step{
		{"AWS tool", a.tool},
		{"Signed in", a.signedIn},
		{"Lagos", a.zone},
		{"Server sizes", a.sizes},
		{"Server limit", a.limit},
		{"Network", a.network},
		{"Disk and addresses", a.room},
		{"Access", a.access},
	}
	if a.Source != nil {
		steps = append(steps[:7], append([]step{{"Peering", a.peering}}, steps[7:]...)...)
	}
	for i, s := range steps {
		stop := w.Start(s.name)
		c, goOn := s.run(ctx)
		stop()
		if err := ctx.Err(); err != nil {
			return r, err
		}
		if c.Name == "" {
			c.Name = s.name
		}
		r.add(c, w)
		if goOn {
			continue
		}
		for _, left := range steps[i+1:] {
			r.add(Check{ID: id(left.name), Name: left.name, State: "waiting", Mark: ui.Item, Value: "checked once that is done"}, w)
		}
		break
	}
	return r, nil
}

func (r *Report) add(c Check, w Watcher) {
	if c.ID == "" {
		c.ID = id(c.Name)
	}
	c.Fix, c.Undo = splitUndo(c.Fix)
	r.Checks = append(r.Checks, c)
	w.Result(c)
}

// undo marks the line that says how to take back the command before it.
const undo = "To undo"

// splitUndo takes those lines, and the command after each, out of fix.
func splitUndo(fix []string) (do, back []string) {
	for i := 0; i < len(fix); i++ {
		if !strings.HasPrefix(fix[i], undo) {
			do = append(do, fix[i])
			continue
		}
		if fix[i] != undo+":" {
			back = append(back, fix[i])
		}
		if i++; i < len(fix) {
			back = append(back, fix[i])
		}
	}
	return do, back
}

func id(name string) string { return strings.ReplaceAll(strings.ToLower(name), " ", "-") }

func pass(v string) Check { return Check{State: "pass", Mark: ui.OK, Value: v} }
func warn(v string, fix ...string) Check {
	return Check{State: "warn", Mark: ui.Warn, Value: v, Fix: fix}
}
func fail(v string, fix ...string) Check {
	return Check{State: "fail", Mark: ui.Fail, Value: v, Fix: fix}
}

// tool: is the aws command here.
func (a *Account) tool(context.Context) (Check, bool) {
	if _, err := a.Env.LookPath("aws"); err != nil {
		fix := []string{"Install it from here, open a new window, then check again:", "  " + install}
		if a.Env.GOOS == "windows" {
			fix = []string{"Install it, open a new window, then check again:", "  " + installWin}
		}
		return fail("AWS's own command line, aws, is not on this machine.", fix...), false
	}
	return pass("installed"), true
}

// signedIn: whose account is it.
func (a *Account) signedIn(ctx context.Context) (Check, bool) {
	var who struct{ Account, Arn string }
	err := a.call(ctx, &who, home, "sts", "get-caller-identity")
	if err != nil {
		again := a.SignIn
		switch {
		case strings.Contains(err.Error(), "aws login"): // newer versions name their own browser sign-in
			again = []string{"aws", "login"}
		case again == nil && a.Login:
			again = []string{"aws", "login"}
		case again == nil:
			again = []string{"aws", "configure"}
		}
		argv := append([]string(nil), again...)
		if a.Profile != "" && !slices.Contains(argv, "--profile") {
			argv = append(argv, "--profile", a.Profile)
		}
		cmd := "  " + strings.Join(again, " ")
		if a.Profile != "" && !strings.Contains(cmd, "--profile") {
			cmd += " --profile " + quoted(a.Profile)
		}
		switch f := classify(err); f.kind {
		case offline:
			c := fail("AWS could not be reached from this machine.", "Check the internet connection, and a proxy or firewall if there is one.")
			c.Raw = f.raw
			return c, false
		case clock:
			c := fail("AWS refused the login because this machine's clock is wrong.", "Set the clock, then check again.")
			c.Raw = f.raw
			return c, false
		default:
			what := "Not signed in to AWS on this machine."
			if a.Profile != "" {
				what = "The login " + a.Profile + " is not working."
			}
			c := fail(what, "Sign in, then check again:", cmd)
			c.Raw = f.raw
			a.report.SignIn = argv
			return c, false
		}
	}
	a.report.Account, a.report.Identity = who.Account, who.Arn
	if strings.HasSuffix(who.Arn, ":root") {
		return warn("account "+who.Account+", as its owner (root)", "It works. AWS advises an ordinary admin user for daily work."), true
	}
	name := who.Arn[strings.LastIndexAny(who.Arn, ":/")+1:]
	return pass("account " + who.Account + ", as " + name), true
}

type zone struct{ ZoneName, OptInStatus, State string }

// zone: is Cape Town on, and is Lagos on.
func (a *Account) zone(ctx context.Context) (Check, bool) {
	var z struct{ AvailabilityZones []zone }
	err := a.call(ctx, &z, Region, "ec2", "describe-availability-zones", "--all-availability-zones",
		"--filters", "Name=group-name,Values="+Group)
	if err != nil {
		f := classify(err)
		if f.kind != notAccepted {
			return f.check("ec2:DescribeAvailabilityZones"), false
		}
		c := a.capeTown(ctx)
		c.Name, c.Raw = "Cape Town", f.raw
		return c, false
	}
	on, state := []string{}, ""
	for _, v := range z.AvailabilityZones {
		if v.OptInStatus == "opted-in" {
			on = append(on, v.ZoneName)
			if v.State != "available" {
				state = v.State
			}
		}
	}
	switch {
	case len(z.AvailabilityZones) == 0:
		return fail("AWS does not list Lagos for this account.", "Ask AWS support why "+Group+" is missing."), false
	case len(on) == 0:
		c := fail("Lagos is off for this account. Turning it on is free.",
			"An admin of the account runs this once, then check again:",
			a.command(Region, "ec2 modify-availability-zone-group --group-name "+Group+" --opt-in-status opted-in"),
			"Once on, only AWS support can turn it off again.")
		return c, false
	}
	a.report.Zones = on
	if state != "" {
		return warn("on, but AWS says it is "+state+" right now", "See https://health.aws.amazon.com/health/status before starting servers."), true
	}
	return pass("on (" + strings.Join(on, ", ") + ")"), true
}

// command is a line to copy. It names the login that was checked, so that it
// can't change another account, and a region, because aws stops without one.
// Both come first: a long line that is copied broken then fails, instead of
// running without them.
func (a *Account) command(region, line string) string {
	return a.commandAs(a.Profile, region, line)
}

func (a *Account) commandAs(profile, region, line string) string {
	// The default login goes unnamed only where aws would pick it anyway.
	other := a.Env.Getenv("AWS_ACCESS_KEY_ID") != "" || a.Env.Getenv("AWS_PROFILE") != "" || a.Env.Getenv("AWS_DEFAULT_PROFILE") != ""
	login := ""
	if profile != "" && (profile != "default" || other) {
		login = "--profile " + quoted(profile) + " "
	}
	return "  aws " + login + "--region " + region + " " + line
}

func quoted(s string) string {
	if plain.MatchString(s) {
		return s
	}
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

var plain = regexp.MustCompile(`^[A-Za-z0-9._@/+-]+$`)

// capeTown says why Cape Town did not accept a login that works elsewhere.
func (a *Account) capeTown(ctx context.Context) Check {
	var r struct {
		Regions []struct{ OptInStatus string }
	}
	err := a.call(ctx, &r, home, "ec2", "describe-regions", "--all-regions", "--region-names", Region)
	if err == nil && len(r.Regions) == 1 && r.Regions[0].OptInStatus != "not-opted-in" {
		return fail("Cape Town, which Lagos is run from, is on but does not accept this login yet.",
			"If it was turned on in the last few hours, wait and check again.",
			"Otherwise sign in to AWS again, then check again.")
	}
	var s struct{ RegionOptStatus string }
	if a.call(ctx, &s, home, "account", "get-region-opt-status", "--region-name", Region) == nil && s.RegionOptStatus == "ENABLING" {
		return fail("Cape Town, which Lagos is run from, is being turned on.", "It takes minutes, sometimes hours. Then check again.")
	}
	return fail("Cape Town, which Lagos is run from, is off for this account. Turning it on is free.",
		"An admin of the account runs this once:",
		a.command(home, "account enable-region --region-name "+Region),
		"It takes minutes, sometimes hours. Then check again.")
}

// sizes: what can be started there. AWS sells fewer sizes in Lagos.
func (a *Account) sizes(ctx context.Context) (Check, bool) {
	var o struct {
		InstanceTypeOfferings []struct{ InstanceType string }
	}
	err := a.call(ctx, &o, Region, "ec2", "describe-instance-type-offerings", "--location-type", "availability-zone",
		"--filters", "Name=location,Values="+strings.Join(a.report.Zones, ","))
	if err != nil {
		return classify(err).check("ec2:DescribeInstanceTypeOfferings"), true
	}
	seen := map[string]bool{}
	for _, t := range o.InstanceTypeOfferings {
		if !seen[t.InstanceType] {
			seen[t.InstanceType] = true
			a.report.Sizes = append(a.report.Sizes, t.InstanceType)
		}
	}
	sort.Strings(a.report.Sizes)
	n := len(a.report.Sizes)
	if n == 0 {
		return fail("AWS lists no server sizes in Lagos for this account.", "Ask AWS support, naming the zone "+strings.Join(a.report.Zones, ", ")+"."), true
	}
	var some []string
	for _, t := range []string{"t3.medium", "t3.xlarge", "m5.xlarge", "r5.xlarge", "m5.2xlarge", "c5.2xlarge", "r5.2xlarge"} {
		if seen[t] && len(some) < 3 {
			some = append(some, t)
		}
	}
	v := fmt.Sprintf("%d to choose from", n)
	if n == 1 {
		v = "one: " + a.report.Sizes[0]
	} else if len(some) > 0 {
		v += ", such as " + strings.Join(some, ", ")
	}
	return pass(v), true
}

// limit: how many CPUs the account may run. New accounts start low.
func (a *Account) limit(ctx context.Context) (Check, bool) {
	value, err := a.quota(ctx, "ec2", quotaCode)
	if err != nil {
		return classify(err).soft("servicequotas:GetServiceQuota"), true
	}
	var used [][]any
	err = a.call(ctx, &used, Region, "ec2", "describe-instances", "--filters", "Name=instance-state-name,Values=pending,running",
		"--query", "Reservations[].Instances[].[InstanceType,CpuOptions.CoreCount,CpuOptions.ThreadsPerCore,InstanceLifecycle]")
	if err != nil {
		return classify(err).soft("ec2:DescribeInstances"), true
	}
	allowed, inUse := int(value), cpus(used)
	left := max(allowed-inUse, 0)
	v := fmt.Sprintf("%d CPUs allowed", allowed)
	if allowed == 1 {
		v = "1 CPU allowed"
	}
	if inUse > 0 {
		v += fmt.Sprintf(", %d in use", inUse)
	}
	if a.CPUs > 0 {
		if left < a.CPUs {
			return fail(fmt.Sprintf("%s: %d needed.", v, a.CPUs), a.more(ctx, "ec2", quotaCode, inUse+a.CPUs, "")...), true
		}
		return pass(fmt.Sprintf("%s, %d needed", v, a.CPUs)), true
	}
	if left >= fewCPUs {
		return pass(v), true
	}
	ask := a.more(ctx, "ec2", quotaCode, 32, "Change 32 to the CPUs you need:")
	switch {
	case left < 2: // the smallest sizes in Lagos have 2
		return fail(v+": no room for even one server.", ask...), true
	}
	return warn(v+": room for small servers only.", ask...), true
}

// cpus adds up the running servers that count towards the limit: bought by
// the hour (not spot), in the ordinary families.
func cpus(rows [][]any) int {
	n := 0
	for _, r := range rows {
		if len(r) != 4 || r[3] != nil {
			continue
		}
		t, _ := r[0].(string)
		if !standard.MatchString(t) {
			continue
		}
		cores, _ := r[1].(float64)
		threads, _ := r[2].(float64)
		n += int(cores * max(threads, 1))
	}
	return n
}

// standard matches the families quotaCode covers. Others that start with the
// same letters (dl1, hpc7g, inf2, trn1) have limits of their own.
var standard = regexp.MustCompile(`^(a|c|d|h|i|m|r|t|z|im|is)[0-9]`)

// network: is there a subnet in Lagos, and can it reach the outside.
func (a *Account) network(ctx context.Context) (Check, bool) {
	var s struct {
		Subnets []struct {
			SubnetId, VpcId, CidrBlock string //nolint:revive // AWS's names
			AvailableIpAddressCount    int    //nolint:revive
		}
	}
	if err := a.call(ctx, &s, Region, "ec2", "describe-subnets"); err != nil {
		return classify(err).check("ec2:DescribeSubnets"), true
	}
	var in struct{ Subnets []struct{ SubnetId string } } //nolint:revive
	if err := a.call(ctx, &in, Region, "ec2", "describe-subnets", "--filters", "Name=availability-zone,Values="+strings.Join(a.report.Zones, ",")); err != nil {
		return classify(err).check("ec2:DescribeSubnets"), true
	}
	lagos := map[string]bool{}
	for _, v := range in.Subnets {
		lagos[v.SubnetId] = true
	}
	taken := map[string][]string{}
	for _, v := range s.Subnets {
		if a.VPC != "" && v.VpcId != a.VPC {
			continue
		}
		taken[v.VpcId] = append(taken[v.VpcId], v.CidrBlock)
		if lagos[v.SubnetId] {
			a.report.Subnets = append(a.report.Subnets, Subnet{ID: v.SubnetId, VPC: v.VpcId, CIDR: v.CidrBlock, Free: v.AvailableIpAddressCount})
		}
	}
	if len(a.report.Subnets) == 0 {
		return a.noSubnet(ctx, taken), true
	}
	var rt struct{ RouteTables []routeTable }
	if err := a.call(ctx, &rt, Region, "ec2", "describe-route-tables"); err != nil {
		a.best = &a.report.Subnets[0]
		return classify(err).soft("ec2:DescribeRouteTables"), true
	}
	a.tables = rt.RouteTables
	best := &a.report.Subnets[0]
	for i := range a.report.Subnets {
		n := &a.report.Subnets[i]
		n.Out = wayOut(rt.RouteTables, n.VPC, n.ID)
		if rank[n.Out] > rank[best.Out] || rank[n.Out] == rank[best.Out] && n.Free > best.Free {
			best = n
		}
	}
	a.best = best
	v := best.ID + ", " + best.CIDR + ", "
	if len(a.report.Subnets) > 1 {
		v = fmt.Sprintf("%d in Lagos, best %s", len(a.report.Subnets), v)
	}
	switch {
	case best.Free == 0:
		return fail(v+"but every address in it is taken.", "Make another subnet in Lagos."), true
	case best.Out == "":
		c := a.noWayOut(ctx, rt.RouteTables, best)
		if a.Source != nil && c.Raw == "" { // the copy goes over the peering
			c.State, c.Mark = "warn", ui.Warn
			c.Value = v + "no way to the internet, which servers need for updates. The copy can use the peering."
			return c, true
		}
		c.Value = v + "but it has no way out, so servers in it can't copy from the old side."
		return c, true
	}
	return pass(v + outWords[best.Out]), true
}

var (
	rank     = map[string]int{"": 0, "nat": 1, "private": 2, "internet": 3}
	outWords = map[string]string{
		"internet": "reaches the internet",
		"nat":      "reaches the internet through a NAT gateway in Cape Town",
		"private":  "reaches a private gateway (VPN or Direct Connect)",
	}
)

type routeTable struct {
	RouteTableId string //nolint:revive
	VpcId        string //nolint:revive
	Associations []struct {
		Main     bool
		SubnetId string //nolint:revive
	}
	Routes []struct {
		DestinationCidrBlock, GatewayId, NatGatewayId, TransitGatewayId, NetworkInterfaceId, VpcPeeringConnectionId, State string //nolint:revive
	}
}

// noWayOut gives the next command towards an internet gateway. Each run
// finds what the last command made, so nothing has to be copied across.
func (a *Account) noWayOut(ctx context.Context, tables []routeTable, n *Subnet) Check {
	const private = "To use a VPN or Direct Connect instead, add its route in the VPC console."
	var g struct {
		InternetGateways []struct {
			InternetGatewayId string                   //nolint:revive
			Attachments       []struct{ VpcId string } //nolint:revive
		}
	}
	if err := a.call(ctx, &g, Region, "ec2", "describe-internet-gateways"); err != nil {
		return classify(err).check("ec2:DescribeInternetGateways")
	}
	mine, spare := "", ""
	for _, v := range g.InternetGateways {
		if len(v.Attachments) == 0 {
			spare = v.InternetGatewayId
		}
		for _, at := range v.Attachments {
			if at.VpcId == n.VPC {
				mine = v.InternetGatewayId
			}
		}
	}
	t := tableOf(tables, n.VPC, n.ID)
	switch {
	case mine != "" && t != nil:
		fix := []string{"Give it a way out through your internet gateway, then check again:",
			a.command(Region, "ec2 create-route --route-table-id "+t.RouteTableId+" --destination-cidr-block 0.0.0.0/0 --gateway-id "+mine)}
		if len(t.Associations) != 1 || t.Associations[0].Main {
			fix = append(fix, "Other subnets that use the same route table get this way out too.")
		}
		return fail("", append(fix, private)...)
	case spare != "":
		return fail("", "Attach your internet gateway to this network, then check again:",
			a.command(Region, "ec2 attach-internet-gateway --internet-gateway-id "+spare+" --vpc-id "+n.VPC), private)
	}
	return fail("", "Make an internet gateway, then check again for the next step:", a.command(Region, "ec2 create-internet-gateway"), private)
}

// tableOf is the subnet's own route table, or its network's main one.
func tableOf(tables []routeTable, vpc, subnet string) *routeTable {
	var mine *routeTable
	for i, t := range tables {
		for _, as := range t.Associations {
			if as.SubnetId == subnet {
				mine = &tables[i]
			} else if as.Main && t.VpcId == vpc && mine == nil {
				mine = &tables[i]
			}
		}
	}
	return mine
}

// wayOut is the best route out that a subnet has.
func wayOut(tables []routeTable, vpc, subnet string) string {
	mine := tableOf(tables, vpc, subnet)
	if mine == nil {
		return ""
	}
	out := ""
	for _, r := range mine.Routes {
		if r.State == "blackhole" {
			continue
		}
		all, k := r.DestinationCidrBlock == "0.0.0.0/0", ""
		switch {
		case strings.HasPrefix(r.GatewayId, "igw-") && all:
			k = "internet"
		case strings.HasPrefix(r.GatewayId, "vgw-"), r.TransitGatewayId != "":
			k = "private"
		case all && (r.NatGatewayId != "" || r.NetworkInterfaceId != ""):
			k = "nat"
		}
		if rank[k] > rank[out] {
			out = k
		}
	}
	return out
}

// noSubnet writes the command that makes one, with a free range of the
// account's own network filled in.
func (a *Account) noSubnet(ctx context.Context, taken map[string][]string) Check {
	const none = "No network in Lagos yet. Making one is free."
	var v struct {
		Vpcs []struct {
			VpcId, CidrBlock string //nolint:revive
			IsDefault        bool
		}
	}
	if err := a.call(ctx, &v, Region, "ec2", "describe-vpcs"); err != nil {
		return classify(err).check("ec2:DescribeVpcs")
	}
	if a.VPC != "" {
		mine := v.Vpcs[:0]
		for _, n := range v.Vpcs {
			if n.VpcId == a.VPC {
				mine = append(mine, n)
			}
		}
		if v.Vpcs = mine; len(mine) == 0 {
			return fail("There is no network "+a.VPC+" in Cape Town.", "Check --vpc.")
		}
	}
	if len(v.Vpcs) == 0 {
		return fail(none, "Make a network in Cape Town first, then check again:", a.command(Region, "ec2 create-default-vpc"))
	}
	sort.SliceStable(v.Vpcs, func(i, j int) bool { return v.Vpcs[i].IsDefault && !v.Vpcs[j].IsDefault })
	for _, n := range v.Vpcs {
		block := freeBlock(n.CidrBlock, taken[n.VpcId])
		if block == "" {
			continue
		}
		return fail(none, "Add one to your network "+n.VpcId+" ("+n.CidrBlock+"); "+block+" is free in it:",
			a.command(Region, "ec2 create-subnet --availability-zone "+a.report.Zones[0]+" --vpc-id "+n.VpcId+" --cidr-block "+block))
	}
	return fail(none, "Your networks in Cape Town are full. Make a new VPC, then check again.")
}

// freeBlock is the first range of network not taken, as large as /24 and as
// small as /28, AWS's smallest.
func freeBlock(network string, taken []string) string {
	n, err := netip.ParsePrefix(network)
	if err != nil || !n.Addr().Is4() {
		return ""
	}
	var used []netip.Prefix
	for _, t := range taken {
		if p, err := netip.ParsePrefix(t); err == nil {
			used = append(used, p)
		}
	}
	for bits := max(24, n.Bits()); bits <= 28; bits++ {
	next:
		for p := netip.PrefixFrom(n.Masked().Addr(), bits); n.Contains(p.Addr()); p = after(p) {
			for _, u := range used {
				if u.Overlaps(p) {
					continue next
				}
			}
			return p.String()
		}
	}
	return ""
}

func after(p netip.Prefix) netip.Prefix {
	b := p.Addr().As4()
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	v += 1 << (32 - p.Bits())
	return netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), p.Bits())
}

// call runs one read-only aws command and reads its answer.
func (a *Account) call(ctx context.Context, into any, region string, args ...string) error {
	return a.callAs(ctx, a.Profile, into, region, args...)
}

func (a *Account) callAs(ctx context.Context, profile string, into any, region string, args ...string) error {
	if !readOnly(args) {
		return fmt.Errorf("refusing to run aws %s: not read-only", strings.Join(args, " "))
	}
	args = append(append([]string{}, args...), "--region", region, "--output", "json", "--cli-connect-timeout", "10", "--cli-read-timeout", "30")
	if profile != "" {
		args = append(args, "--profile", profile)
	}
	// Logins from AWS's older worldwide sign-in address are refused in
	// regions that start off, such as Cape Town; the regional one works.
	c := sessions.Command{Name: "aws", Args: args, Env: []string{"AWS_PAGER=", "AWS_STS_REGIONAL_ENDPOINTS=regional"}}
	timeout := a.Timeout
	if timeout == 0 {
		timeout = 45 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	a.report.Commands = append(a.report.Commands, "aws "+strings.Join(args, " "))
	out, err := a.Env.Run(cctx, c)
	if err != nil {
		if cctx.Err() != nil && ctx.Err() == nil {
			return errSlow
		}
		return errors.New(redact.String(strings.TrimSpace(err.Error())))
	}
	if err := json.Unmarshal(out, into); err != nil {
		return fmt.Errorf("reading aws's answer: %w", err)
	}
	return nil
}

var errSlow = errors.New("Connect timeout: no answer in time")

// readOnly is the guard on every command: AWS names its reading calls
// describe-, get- and list-. The one other is the question what a login may do.
func readOnly(args []string) bool {
	if len(args) < 2 {
		return false
	}
	if args[0] == "iam" && args[1] == "simulate-principal-policy" {
		return true
	}
	for _, p := range []string{"describe-", "get-", "list-"} {
		if strings.HasPrefix(args[1], p) {
			return true
		}
	}
	return false
}
