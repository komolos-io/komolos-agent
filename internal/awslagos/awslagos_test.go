package awslagos

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// cloud is a stand-in for the aws command: what it answers to each call, and
// what was asked.
type cloud struct {
	answers map[string]string // "ec2 describe-subnets" or, with a filter, "ec2 describe-subnets lagos"
	errs    map[string]string
	env     map[string]string
	missing bool
	asked   []string
	source  string // the source's region; its answers start with "source "
	set     func(*Account)
}

const denied = "An error occurred (UnauthorizedOperation) when calling the DescribeX operation: You are not authorized to perform this operation."
const regionOff = "\nAn error occurred (AuthFailure) when calling the DescribeAvailabilityZones operation: AWS was not able to validate the provided access credentials"

func ready() *cloud {
	return &cloud{errs: map[string]string{}, env: map[string]string{}, answers: map[string]string{
		"sts get-caller-identity":                                             `{"Account":"123456789012","Arn":"arn:aws:iam::123456789012:user/ada"}`,
		"ec2 describe-availability-zones":                                     `{"AvailabilityZones":[{"ZoneName":"af-south-1-los-1a","OptInStatus":"opted-in","State":"available"}]}`,
		"ec2 describe-instance-type-offerings":                                `{"InstanceTypeOfferings":[{"InstanceType":"t3.medium"},{"InstanceType":"m5.xlarge"}]}`,
		"service-quotas get-service-quota":                                    `{"Quota":{"Value":32.0}}`,
		"service-quotas list-service-quotas":                                  `{"Quotas":[{"QuotaCode":"L-GP2","QuotaName":"Storage for General Purpose SSD (gp2) volumes, in TiB","Value":50}]}`,
		"service-quotas list-requested-service-quota-change-history-by-quota": `[]`,
		"ec2 describe-volumes":                                                `2048`,
		"ec2 describe-addresses":                                              `1`,
		"iam simulate-principal-policy":                                       allowed(prepareRights...),
		"ec2 describe-instances":                                              `[["t3.xlarge",2,2,null],["m5.large",1,2,"spot"],["inf2.xlarge",2,2,null]]`,
		"ec2 describe-subnets":                                                `{"Subnets":[{"SubnetId":"subnet-ct","VpcId":"vpc-1","CidrBlock":"10.0.0.0/24"},{"SubnetId":"subnet-los","VpcId":"vpc-1","CidrBlock":"10.0.1.0/24","AvailableIpAddressCount":250}]}`,
		"ec2 describe-subnets lagos":                                          `{"Subnets":[{"SubnetId":"subnet-los"}]}`,
		"ec2 describe-route-tables":                                           `{"RouteTables":[{"RouteTableId":"rtb-1","VpcId":"vpc-1","Associations":[{"Main":true}],"Routes":[{"DestinationCidrBlock":"0.0.0.0/0","GatewayId":"igw-1","State":"active"}]}]}`,
		"ec2 describe-vpcs":                                                   `{"Vpcs":[{"VpcId":"vpc-1","CidrBlock":"10.0.0.0/16"}]}`,
		"ec2 describe-internet-gateways":                                      `{"InternetGateways":[]}`,
		"ec2 describe-regions":                                                `{"Regions":[{"OptInStatus":"not-opted-in"}]}`,
		"account get-region-opt-status":                                       `{"RegionOptStatus":"DISABLED"}`,
	}}
}

func (c *cloud) run(t *testing.T, profile string) (*Report, map[string]Check) {
	t.Helper()
	a := &Account{Profile: profile, Env: sessions.Env{
		GOOS: "linux", Now: time.Now, Getenv: func(k string) string { return c.env[k] },
		LookPath: func(string) (string, error) {
			if c.missing {
				return "", errors.New("not found")
			}
			return "/usr/bin/aws", nil
		},
		Run: func(_ context.Context, cmd sessions.Command) ([]byte, error) {
			line := strings.Join(cmd.Args, " ")
			c.asked = append(c.asked, line)
			k := cmd.Args[0] + " " + cmd.Args[1]
			if k == "ec2 describe-subnets" && strings.Contains(line, "Name=availability-zone,Values=af-south-1-los-1a") {
				k += " lagos"
			}
			if c.source != "" && strings.Contains(line, "--region "+c.source) {
				k = "source " + k
			}
			if k == "service-quotas get-service-quota" {
				for _, code := range []string{addressCode, peeringCode} {
					if _, ok := c.answers[code]; ok && strings.Contains(line, code) {
						k = code
					}
				}
			}
			if e, ok := c.errs[k]; ok {
				return nil, errors.New(e)
			}
			v, ok := c.answers[k]
			if !ok {
				t.Errorf("unexpected call: aws %s", line)
			}
			return []byte(v), nil
		},
	}}
	if c.set != nil {
		c.set(a)
	}
	r, err := a.Run(context.Background(), quiet{})
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]Check{}
	for _, k := range r.Checks {
		by[k.Name] = k
	}
	return r, by
}

type quiet struct{}

func (quiet) Start(string) func() { return func() {} }
func (quiet) Result(Check)        {}

func TestReadyAccount(t *testing.T) {
	c := ready()
	r, by := c.run(t, "")
	if !r.Ready() || r.Verdict() != "Ready for servers in Lagos." || len(r.Checks) != 8 {
		t.Fatalf("%s\n%+v", r.Verdict(), r.Checks)
	}
	// Spot servers and families with limits of their own don't count.
	if v := by["Server limit"].Value; v != "32 CPUs allowed, 4 in use" {
		t.Error(v)
	}
	if v := by["Network"].Value; v != "subnet-los, 10.0.1.0/24, reaches the internet" {
		t.Error(v)
	}
	// Every command must be one that only reads.
	for _, line := range c.asked {
		verb := strings.Fields(line)[1]
		if !strings.HasPrefix(verb, "describe-") && !strings.HasPrefix(verb, "get-") && !strings.HasPrefix(verb, "list-") && verb != "simulate-principal-policy" {
			t.Errorf("not a reading command: aws %s", line)
		}
	}
	if !strings.Contains(r.Markdown(), "| Lagos | ready |") {
		t.Error(r.Markdown())
	}
}

func TestGuardRefusesToChange(t *testing.T) {
	a := &Account{Env: sessions.Env{Run: func(context.Context, sessions.Command) ([]byte, error) {
		t.Fatal("a changing command ran")
		return nil, nil
	}}, report: &Report{}}
	for _, args := range [][]string{{"ec2", "create-subnet"}, {"ec2", "modify-availability-zone-group"}, {"account", "enable-region"}, {"ec2", "run-instances"}, {"ec2"}, {"iam", "create-role"}, {"ec2", "simulate-principal-policy"}} {
		if a.call(context.Background(), nil, Region, args...) == nil {
			t.Errorf("%v was allowed", args)
		}
	}
}

func TestWhatToDo(t *testing.T) {
	cases := []struct {
		name    string
		change  func(*cloud)
		profile string
		check   string
		state   string
		want    string // in the value or what to do
		waiting int
	}{
		{"no aws", func(c *cloud) { c.missing = true }, "", "AWS tool", "fail", "getting-started-install", 7},
		{"signed out", func(c *cloud) {
			c.errs["sts get-caller-identity"] = "Unable to locate credentials. You can configure credentials by running \"aws configure\"."
		}, "", "Signed in", "fail", "aws configure", 6},
		{"signed out, newer aws", func(c *cloud) {
			c.errs["sts get-caller-identity"] = "aws: [ERROR]: Your session has expired. Please reauthenticate using 'aws login'."
		}, "work", "Signed in", "fail", "aws login --profile work", 6},
		{"offline", func(c *cloud) {
			c.errs["sts get-caller-identity"] = `Could not connect to the endpoint URL: "https://sts.us-east-1.amazonaws.com/"`
		}, "", "Signed in", "fail", "could not be reached", 6},
		{"wrong clock", func(c *cloud) {
			c.errs["sts get-caller-identity"] = "An error occurred (SignatureDoesNotMatch) when calling the GetCallerIdentity operation: Signature expired: 20261227T1 is now earlier than 20261227T2"
		}, "", "Signed in", "fail", "clock", 6},
		{"owner", func(c *cloud) {
			c.answers["sts get-caller-identity"] = `{"Account":"1","Arn":"arn:aws:iam::1:root"}`
		}, "", "Signed in", "warn", "owner (root)", 0},
		{"Cape Town off", func(c *cloud) { c.errs["ec2 describe-availability-zones"] = regionOff }, "", "Cape Town", "fail",
			"aws --region us-east-1 account enable-region --region-name af-south-1", 5},
		{"Cape Town coming on", func(c *cloud) {
			c.errs["ec2 describe-availability-zones"] = regionOff
			c.answers["account get-region-opt-status"] = `{"RegionOptStatus":"ENABLING"}`
		}, "", "Cape Town", "fail", "is being turned on", 5},
		{"Cape Town on, login refused", func(c *cloud) {
			c.errs["ec2 describe-availability-zones"] = regionOff
			c.answers["ec2 describe-regions"] = `{"Regions":[{"OptInStatus":"opted-in"}]}`
		}, "", "Cape Town", "fail", "does not accept this login", 5},
		{"Lagos off", func(c *cloud) {
			c.answers["ec2 describe-availability-zones"] = `{"AvailabilityZones":[{"ZoneName":"af-south-1-los-1a","OptInStatus":"not-opted-in","State":"available"}]}`
		}, "shop prod", "Lagos", "fail", `aws --profile "shop prod" --region af-south-1 ec2 modify-availability-zone-group`, 5},
		{"account not finished", func(c *cloud) {
			c.errs["ec2 describe-availability-zones"] = "An error occurred (OptInRequired) when calling the DescribeAvailabilityZones operation: You are not subscribed to this service."
		}, "", "Lagos", "fail", "has not finished setting this account up", 5},
		{"may not look", func(c *cloud) { c.errs["ec2 describe-availability-zones"] = denied }, "", "Lagos", "fail", "ec2:DescribeAvailabilityZones", 5},
		{"nothing sold", func(c *cloud) { c.answers["ec2 describe-instance-type-offerings"] = `{"InstanceTypeOfferings":[]}` }, "", "Server sizes", "fail", "no server sizes", 0},
		{"new account's limit", func(c *cloud) { c.answers["service-quotas get-service-quota"] = `{"Quota":{"Value":5.0}}` }, "", "Server limit", "fail", "--desired-value 32", 0},
		{"tight limit", func(c *cloud) { c.answers["service-quotas get-service-quota"] = `{"Quota":{"Value":8.0}}` }, "", "Server limit", "warn", "small servers only", 0},
		{"limit not readable", func(c *cloud) { c.errs["service-quotas get-service-quota"] = denied }, "", "Server limit", "warn", "Not checked", 0},
		{"no subnet", func(c *cloud) { c.answers["ec2 describe-subnets lagos"] = `{"Subnets":[]}` }, "", "Network", "fail",
			"create-subnet --availability-zone af-south-1-los-1a --vpc-id vpc-1 --cidr-block 10.0.2.0/24", 0},
		{"no network", func(c *cloud) {
			c.answers["ec2 describe-subnets"], c.answers["ec2 describe-subnets lagos"], c.answers["ec2 describe-vpcs"] = `{}`, `{}`, `{}`
		}, "", "Network", "fail", "create-default-vpc", 0},
		{"no way out", func(c *cloud) { c.answers["ec2 describe-route-tables"] = `{"RouteTables":[]}` }, "", "Network", "fail", "create-internet-gateway", 0},
		{"gateway not attached", func(c *cloud) {
			c.answers["ec2 describe-route-tables"] = `{"RouteTables":[]}`
			c.answers["ec2 describe-internet-gateways"] = `{"InternetGateways":[{"InternetGatewayId":"igw-9"}]}`
		}, "", "Network", "fail", "attach-internet-gateway --internet-gateway-id igw-9 --vpc-id vpc-1", 0},
		{"no route to the gateway", func(c *cloud) {
			c.answers["ec2 describe-route-tables"] = `{"RouteTables":[{"RouteTableId":"rtb-1","VpcId":"vpc-1","Associations":[{"Main":true}],"Routes":[{"DestinationCidrBlock":"0.0.0.0/0","GatewayId":"igw-old","State":"blackhole"}]}]}`
			c.answers["ec2 describe-internet-gateways"] = `{"InternetGateways":[{"InternetGatewayId":"igw-9","Attachments":[{"VpcId":"vpc-1"}]}]}`
		}, "", "Network", "fail", "create-route --route-table-id rtb-1 --destination-cidr-block 0.0.0.0/0 --gateway-id igw-9", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := ready()
			c.change(cl)
			r, by := cl.run(t, c.profile)
			k, ok := by[c.check]
			if !ok || k.State != c.state || !strings.Contains(k.Value+"\n"+strings.Join(k.Fix, "\n"), c.want) {
				t.Errorf("%s: %+v", c.check, k)
			}
			if r.Count("waiting") != c.waiting || r.Ready() != (c.state == "warn") {
				t.Errorf("waiting %d, ready %v", r.Count("waiting"), r.Ready())
			}
		})
	}
}

// Another login that aws would pick first must not get the command meant for
// this one.
func TestCommandNamesTheLogin(t *testing.T) {
	off := `{"AvailabilityZones":[{"ZoneName":"af-south-1-los-1a","OptInStatus":"not-opted-in"}]}`
	for env, want := range map[string]bool{"": false, "AWS_ACCESS_KEY_ID": true, "AWS_PROFILE": true} {
		c := ready()
		c.answers["ec2 describe-availability-zones"] = off
		c.env[env] = "x"
		_, by := c.run(t, "default")
		if got := strings.Contains(strings.Join(by["Lagos"].Fix, "\n"), "--profile default"); got != want {
			t.Errorf("with %q set: names the login %v, want %v", env, got, want)
		}
	}
}

func TestFreeBlock(t *testing.T) {
	for _, c := range []struct {
		network string
		taken   []string
		want    string
	}{
		{"172.31.0.0/16", []string{"172.31.0.0/20", "172.31.16.0/20", "172.31.32.0/20"}, "172.31.48.0/24"},
		{"10.0.0.0/16", nil, "10.0.0.0/24"},
		{"10.0.0.0/24", []string{"10.0.0.0/25"}, "10.0.0.128/25"},
		{"10.0.0.0/28", nil, "10.0.0.0/28"},
		{"10.0.0.0/24", []string{"10.0.0.0/24"}, ""},
		{"10.0.0.0/23", []string{"10.0.0.0/25", "10.0.1.128/25"}, "10.0.0.128/25"},
		{"not a network", nil, ""},
	} {
		if got := freeBlock(c.network, c.taken); got != c.want {
			t.Errorf("freeBlock(%s, %v) = %q, want %q", c.network, c.taken, got, c.want)
		}
	}
}

func TestWayOut(t *testing.T) {
	route := func(dest, gw, nat, tgw string) routeTable {
		t := routeTable{VpcId: "v"}
		t.Associations = append(t.Associations, struct {
			Main     bool
			SubnetId string //nolint:revive
		}{SubnetId: "s"})
		t.Routes = append(t.Routes, struct {
			DestinationCidrBlock, GatewayId, NatGatewayId, TransitGatewayId, NetworkInterfaceId, VpcPeeringConnectionId, State string //nolint:revive
		}{DestinationCidrBlock: dest, GatewayId: gw, NatGatewayId: nat, TransitGatewayId: tgw})
		return t
	}
	for want, r := range map[string]routeTable{
		"internet": route("0.0.0.0/0", "igw-1", "", ""),
		"nat":      route("0.0.0.0/0", "", "nat-1", ""),
		"private":  route("192.168.0.0/16", "vgw-1", "", ""),
		"":         route("10.0.0.0/16", "local", "", ""),
	} {
		if got := wayOut([]routeTable{r}, "v", "s"); got != want {
			t.Errorf("way out = %q, want %q", got, want)
		}
	}
	// The subnet's own table wins over the network's main one.
	main := route("0.0.0.0/0", "igw-1", "", "")
	main.Associations[0].Main, main.Associations[0].SubnetId = true, ""
	if got := wayOut([]routeTable{main, route("10.0.0.0/16", "local", "", "")}, "v", "s"); got != "" {
		t.Errorf("used the main table: %q", got)
	}
}

// The verdict names what failed, so it says so when the check itself has
// gone by.
func TestVerdictNamesWhatFailed(t *testing.T) {
	r := &Report{Checks: []Check{{Name: "Network", State: "fail"}, {Name: "Peering", State: "fail"}, {Name: "Access", State: "pass"}}}
	if got := r.Verdict(); got != "Not ready yet. 2 things to do: Network, Peering." {
		t.Error(got)
	}
	r.Checks = []Check{{Name: "Signed in", State: "fail"}, {Name: "Lagos", State: "waiting"}}
	if got := r.Verdict(); got != "Not ready yet. 1 thing to do: Signed in. Then check again for the rest." {
		t.Error(got)
	}
}
