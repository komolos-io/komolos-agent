package awslagos

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func allowed(rights ...string) string {
	var out [][]string
	for _, r := range rights {
		out = append(out, []string{r, "allowed"})
	}
	b, _ := json.Marshal(out)
	return string(b)
}

const openACL = `{"NetworkAcls":[{"NetworkAclId":"acl-1","Entries":[
	{"RuleNumber":100,"Protocol":"-1","RuleAction":"allow","Egress":true,"CidrBlock":"0.0.0.0/0"},{"RuleNumber":100,"Protocol":"-1","RuleAction":"allow","Egress":false,"CidrBlock":"0.0.0.0/0"},
	{"RuleNumber":32767,"Protocol":"-1","RuleAction":"deny","Egress":true,"CidrBlock":"0.0.0.0/0"},{"RuleNumber":32767,"Protocol":"-1","RuleAction":"deny","Egress":false,"CidrBlock":"0.0.0.0/0"}]}]}`

// peered is an account in Lagos joined to a source in Ireland, in another
// account, with nothing left to do.
func peered() *cloud {
	c := ready()
	c.source = "eu-west-1"
	c.set = func(a *Account) {
		a.Source = &Source{IP: "10.9.1.20", Port: 5432, Region: "eu-west-1", Profile: "old"}
	}
	for k, v := range map[string]string{
		"ec2 describe-vpcs":                        `{"Vpcs":[{"VpcId":"vpc-1","CidrBlock":"10.0.0.0/16","OwnerId":"123456789012"}]}`,
		"ec2 describe-route-tables":                `{"RouteTables":[{"RouteTableId":"rtb-1","VpcId":"vpc-1","Associations":[{"Main":true}],"Routes":[{"DestinationCidrBlock":"0.0.0.0/0","GatewayId":"igw-1","State":"active"},{"DestinationCidrBlock":"10.9.0.0/16","VpcPeeringConnectionId":"pcx-1","State":"active"}]}]}`,
		"ec2 describe-vpc-peering-connections":     `{"VpcPeeringConnections":[{"VpcPeeringConnectionId":"pcx-0","RequesterVpcInfo":{"VpcId":"vpc-1"},"AccepterVpcInfo":{"VpcId":"vpc-9"},"Status":{"Code":"deleted"}},{"VpcPeeringConnectionId":"pcx-1","RequesterVpcInfo":{"VpcId":"vpc-1"},"AccepterVpcInfo":{"VpcId":"vpc-9"},"Status":{"Code":"active"}}]}`,
		"ec2 describe-network-acls":                openACL,
		"source ec2 describe-network-acls":         openACL,
		"source ec2 describe-network-interfaces":   `{"NetworkInterfaces":[{"OwnerId":"210987654321","VpcId":"vpc-9","SubnetId":"subnet-db","Groups":[{"GroupId":"sg-db"}]}]}`,
		"source ec2 describe-vpcs":                 `{"Vpcs":[{"VpcId":"vpc-9","CidrBlock":"10.9.0.0/16","OwnerId":"210987654321"}]}`,
		"source ec2 describe-route-tables":         `{"RouteTables":[{"RouteTableId":"rtb-9","VpcId":"vpc-9","Associations":[{"Main":true}],"Routes":[{"DestinationCidrBlock":"10.0.0.0/16","VpcPeeringConnectionId":"pcx-1","State":"active"}]}]}`,
		"source ec2 describe-security-group-rules": `{"SecurityGroupRules":[{"IpProtocol":"tcp","FromPort":5432,"ToPort":5432,"CidrIpv4":"10.0.1.0/24"}]}`,
		peeringCode: `{"Quota":{"Value":50}}`,
	} {
		c.answers[k] = v
	}
	return c
}

func TestPeering(t *testing.T) {
	none := `{"VpcPeeringConnections":[]}`
	rules := func(r string) func(*cloud) {
		return func(c *cloud) {
			c.answers["source ec2 describe-security-group-rules"] = `{"SecurityGroupRules":[` + r + `]}`
		}
	}
	pending := func(from, to string) func(*cloud) {
		return func(c *cloud) {
			c.answers["ec2 describe-vpc-peering-connections"] = `{"VpcPeeringConnections":[{"VpcPeeringConnectionId":"pcx-2","RequesterVpcInfo":{"VpcId":"` + from + `"},"AccepterVpcInfo":{"VpcId":"` + to + `"},"Status":{"Code":"pending-acceptance"}}]}`
		}
	}
	const noRoutes = `{"RouteTables":[{"RouteTableId":"rtb-9","VpcId":"vpc-9","Associations":[{"Main":true}],"Routes":[]}]}`
	for _, c := range []struct {
		name   string
		change func(*cloud)
		state  string
		want   []string
		not    string
	}{
		{"all there", func(*cloud) {}, "pass", []string{"pcx-1", "port 5432", "not connected to yet"}, ""},
		{"not asked for", func(c *cloud) { c.answers["ec2 describe-vpc-peering-connections"] = none }, "fail",
			[]string{"aws --region af-south-1 ec2 create-vpc-peering-connection --vpc-id vpc-1 --peer-vpc-id vpc-9 --peer-owner-id 210987654321 --peer-region eu-west-1", "with the ID it answers", "delete-vpc-peering-connection"}, ""},
		{"all peerings used", func(c *cloud) {
			c.answers["ec2 describe-vpc-peering-connections"] = `{"VpcPeeringConnections":[{"VpcPeeringConnectionId":"pcx-7","RequesterVpcInfo":{"VpcId":"vpc-1"},"AccepterVpcInfo":{"VpcId":"vpc-7"},"Status":{"Code":"active"}}]}`
			c.answers[peeringCode] = `{"Quota":{"Value":1}}`
		}, "fail", []string{"already has all 1", "--service-code vpc --quota-code L-7E9ECCDB --desired-value 2"}, "create-vpc-peering-connection"},
		{"waits for them", pending("vpc-1", "vpc-9"), "fail", []string{"account 210987654321", "aws --profile old --region eu-west-1 ec2 accept-vpc-peering-connection --vpc-peering-connection-id pcx-2"}, ""},
		{"waits for us", pending("vpc-9", "vpc-1"), "fail", []string{"your yes", "aws --region af-south-1 ec2 accept-vpc-peering-connection"}, "--profile old"},
		{"same addresses", func(c *cloud) {
			c.answers["source ec2 describe-vpcs"] = `{"Vpcs":[{"VpcId":"vpc-9","CidrBlock":"10.9.0.0/16","CidrBlockAssociationSet":[{"CidrBlock":"10.0.128.0/17","CidrBlockState":{"State":"associated"}}]}]}`
		}, "fail", []string{"10.0.0.0/16 and 10.0.128.0/17", "create-vpc --cidr-block 10.60.0.0/16", "--vpc"}, "create-vpc-peering"},
		{"no route back", func(c *cloud) { c.answers["source ec2 describe-route-tables"] = noRoutes }, "fail",
			[]string{"the route back", "aws --profile old --region eu-west-1 ec2 create-route --route-table-id rtb-9 --destination-cidr-block 10.0.0.0/16 --vpc-peering-connection-id pcx-1", "ec2 delete-route --route-table-id rtb-9"}, "route from Lagos"},
		{"route from Lagos left from an old peering", func(c *cloud) {
			c.answers["ec2 describe-route-tables"] = strings.Replace(c.answers["ec2 describe-route-tables"], `"pcx-1","State":"active"`, `"pcx-0","State":"blackhole"`, 1)
		}, "fail", []string{"the route from Lagos", "ec2 replace-route --route-table-id rtb-1 --destination-cidr-block 10.9.0.0/16 --vpc-peering-connection-id pcx-1", "check what uses it"}, "create-route"},
		{"a narrower route wins", func(c *cloud) {
			c.answers["ec2 describe-route-tables"] = strings.Replace(c.answers["ec2 describe-route-tables"], `"Routes":[`, `"Routes":[{"DestinationCidrBlock":"10.9.1.0/24","TransitGatewayId":"tgw-1","State":"active"},`, 1)
		}, "fail", []string{"the route from Lagos"}, ""},
		{"closed port", rules(`{"IpProtocol":"tcp","FromPort":443,"ToPort":443,"CidrIpv4":"0.0.0.0/0"},{"IsEgress":true,"IpProtocol":"-1","CidrIpv4":"0.0.0.0/0"}`), "fail",
			[]string{"port 5432 in the source's security group", "authorize-security-group-ingress --group-id sg-db --protocol tcp --port 5432 --cidr 10.0.1.0/24", "revoke-security-group-ingress"}, ""},
		{"open to half of Lagos", rules(`{"IpProtocol":"tcp","FromPort":5432,"ToPort":5432,"CidrIpv4":"10.0.1.0/25"}`), "fail", []string{"security group"}, ""},
		{"open by a list", rules(`{"IpProtocol":"tcp","FromPort":5432,"ToPort":5432,"PrefixListId":"pl-1"}`), "warn", []string{"Not sure", "may open it"}, "missing"},
		{"everything open", rules(`{"IpProtocol":"-1","FromPort":-1,"ToPort":-1,"CidrIpv4":"0.0.0.0/0"}`), "pass", []string{"5432"}, ""},
		{"two things at once", func(c *cloud) {
			c.answers["source ec2 describe-route-tables"] = noRoutes
			rules("")(c)
		}, "fail", []string{"the route back; port 5432", "create-route", "authorize-security-group-ingress"}, ""},
		{"answers closed on the source's ACL", func(c *cloud) {
			c.answers["source ec2 describe-network-acls"] = `{"NetworkAcls":[{"NetworkAclId":"acl-9","Entries":[{"RuleNumber":50,"Protocol":"6","RuleAction":"allow","Egress":true,"CidrBlock":"0.0.0.0/0","PortRange":{"From":443,"To":443}},{"RuleNumber":100,"Protocol":"-1","RuleAction":"allow","Egress":false,"CidrBlock":"0.0.0.0/0"}]}]}`
		}, "fail", []string{"the source's network ACL for ports 1024 to 65535, egress", "--network-acl-id acl-9 --egress --rule-number 49 --protocol 6 --port-range From=1024,To=65535 --cidr-block 10.0.1.0/24"}, "ingress"},
		{"transit gateway", func(c *cloud) {
			c.answers["ec2 describe-vpc-peering-connections"] = none
			for _, k := range []string{"ec2 describe-route-tables", "source ec2 describe-route-tables"} {
				c.answers[k] = strings.Replace(c.answers[k], `"VpcPeeringConnectionId":"pcx-1"`, `"TransitGatewayId":"tgw-1"`, 1)
			}
		}, "warn", []string{"transit gateway", "Test it"}, "create-vpc-peering"},
		{"wrong address", func(c *cloud) { c.answers["source ec2 describe-network-interfaces"] = `{}` }, "fail", []string{"Nothing in eu-west-1"}, ""},
		{"address used twice", func(c *cloud) {
			c.answers["source ec2 describe-network-interfaces"] = `{"NetworkInterfaces":[{"VpcId":"vpc-9"},{"VpcId":"vpc-8"}]}`
		}, "fail", []string{"--source-vpc: vpc-8, vpc-9"}, ""},
		{"source not readable", func(c *cloud) { c.errs["source ec2 describe-network-interfaces"] = denied }, "fail", []string{"the source's AWS account", "ec2:DescribeNetworkInterfaces"}, ""},
		{"rules not readable", func(c *cloud) { c.errs["source ec2 describe-security-group-rules"] = denied }, "fail", []string{"ec2:DescribeSecurityGroupRules"}, ""},
		{"ACL not readable", func(c *cloud) { c.errs["ec2 describe-network-acls"] = denied }, "warn", []string{"Lagos's network ACL was not readable"}, ""},
		{"no network in Lagos", func(c *cloud) { c.answers["ec2 describe-subnets lagos"] = `{}` }, "waiting", []string{"network in Lagos"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := peered()
			c.change(cl)
			r, by := cl.run(t, "")
			k := by["Peering"]
			all := k.Value + "\n" + strings.Join(append(append([]string{}, k.Fix...), k.Undo...), "\n")
			// Every command that makes something says how to take it back.
			if mk := strings.Count(strings.Join(k.Fix, "\n"), " ec2 create-") + strings.Count(strings.Join(k.Fix, "\n"), " ec2 authorize-"); mk != strings.Count(strings.Join(k.Undo, "\n"), "  aws ") {
				t.Errorf("%d made, undo: %v", mk, k.Undo)
			}
			if len(k.Undo) > 0 && !strings.Contains(r.Markdown(), strings.TrimSpace(k.Undo[len(k.Undo)-1])) {
				t.Error("the report leaves out the undo")
			}
			if k.State != c.state {
				t.Errorf("%s, want %s: %s", k.State, c.state, all)
			}
			for _, w := range c.want {
				if !strings.Contains(all, w) {
					t.Errorf("no %q in:\n%s", w, all)
				}
			}
			if c.not != "" && strings.Contains(all, c.not) {
				t.Errorf("%q in:\n%s", c.not, all)
			}
			if c.state == "fail" && r.Ready() {
				t.Error("called ready")
			}
			rightsKnown(t, cl, r)
		})
	}
}

// Without the internet a joined source can still be copied from.
func TestPeeredWithoutInternet(t *testing.T) {
	c := peered()
	c.answers["ec2 describe-route-tables"] = strings.Replace(c.answers["ec2 describe-route-tables"], `"GatewayId":"igw-1"`, `"GatewayId":"local"`, 1)
	r, by := c.run(t, "")
	if by["Network"].State != "warn" || by["Peering"].State != "pass" || !r.Ready() {
		t.Errorf("%+v\n%+v", by["Network"], by["Peering"])
	}
}

func TestChosenNetwork(t *testing.T) {
	c := ready()
	c.set = func(a *Account) { a.VPC = "vpc-2" }
	c.answers["ec2 describe-vpcs"] = `{"Vpcs":[{"VpcId":"vpc-1","CidrBlock":"10.0.0.0/16"},{"VpcId":"vpc-2","CidrBlock":"10.60.0.0/16"}]}`
	_, by := c.run(t, "")
	if f := strings.Join(by["Network"].Fix, "\n"); !strings.Contains(f, "--vpc-id vpc-2 --cidr-block 10.60.0.0/24") {
		t.Error(f)
	}
}

func TestRoom(t *testing.T) {
	asked := "service-quotas list-requested-service-quota-change-history-by-quota"
	for _, c := range []struct {
		name         string
		cpus, diskGB int
		change       func(*cloud)
		check, state string
		want, not    string
	}{
		{"enough", 28, 40000, func(*cloud) {}, "Disk and addresses", "pass", "48 TiB of disk left, 39 TiB needed; 31 fixed public addresses left", ""},
		{"disk too small", 0, 50000, func(*cloud) {}, "Disk and addresses", "fail", "--service-code ebs --quota-code L-GP2 --desired-value 51", ""},
		{"disk nearly used", 0, 0, func(c *cloud) { c.answers["ec2 describe-volumes"] = "51100" }, "Disk and addresses", "warn", "100 GiB of disk left", ""},
		{"disk limit unknown", 0, 9, func(c *cloud) {
			c.answers["service-quotas list-service-quotas"], c.answers["service-quotas list-aws-default-service-quotas"] = `{}`, `{}`
		}, "Disk and addresses", "warn", "not checked", ""},
		{"limit never changed", 0, 9, func(c *cloud) {
			c.answers["service-quotas list-aws-default-service-quotas"] = c.answers["service-quotas list-service-quotas"]
			c.answers["service-quotas list-service-quotas"] = `{}`
		}, "Disk and addresses", "pass", "48 TiB", ""},
		{"no address left", 0, 0, func(c *cloud) {
			c.answers[addressCode], c.answers["ec2 describe-addresses"] = `{"Quota":{"Value":5}}`, "5"
		}, "Disk and addresses", "warn", "--quota-code L-0263D0A3 --desired-value 6", ""},
		{"CPUs fit", 28, 0, func(*cloud) {}, "Server limit", "pass", "28 needed", ""},
		{"CPUs don't", 29, 0, func(*cloud) {}, "Server limit", "fail", "--desired-value 33", ""},
		{"already asked", 29, 0, func(c *cloud) { c.answers[asked] = `[["DENIED",99],["CASE_OPENED",64]]` }, "Server limit", "fail", "64 was already asked for", "request-service-quota-increase"},
		{"asked for too little", 60, 0, func(c *cloud) { c.answers[asked] = `[["PENDING",40]]` }, "Server limit", "fail", "but 64 is needed", "request-service-quota-increase"},
		{"turned down", 29, 0, func(c *cloud) { c.answers[asked] = `[["DENIED",99]]` }, "Server limit", "fail", "request-service-quota-increase", "already"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := ready()
			cl.set = func(a *Account) { a.CPUs, a.DiskGB = c.cpus, c.diskGB }
			c.change(cl)
			r, by := cl.run(t, "")
			k := by[c.check]
			all := k.Value + "\n" + strings.Join(k.Fix, "\n")
			if k.State != c.state || !strings.Contains(all, c.want) || c.not != "" && strings.Contains(all, c.not) {
				t.Errorf("%s: %s", k.State, all)
			}
			rightsKnown(t, cl, r)
		})
	}
}

func TestAccess(t *testing.T) {
	sso := `{"Account":"1","Arn":"arn:aws:sts::1:assumed-role/Admins/ada"}`
	for _, c := range []struct {
		name        string
		change      func(*cloud)
		state, want string
		mayNot      int
	}{
		{"everything", func(*cloud) {}, "pass", "make the network and server", 0},
		{"look only", func(c *cloud) { c.answers["iam simulate-principal-policy"] = `[["ec2:CreateRoute","implicitDeny"]]` }, "pass", "look only", len(prepareRights)},
		{"all but one", func(c *cloud) { c.answers["iam simulate-principal-policy"] = allowed(prepareRights[1:]...) }, "pass", "except " + prepareRights[0], 1},
		{"some", func(c *cloud) { c.answers["iam simulate-principal-policy"] = allowed(prepareRights[4:]...) }, "pass", "and 3 more", 4},
		{"no answer", func(c *cloud) { c.answers["iam simulate-principal-policy"] = `[]` }, "warn", "Not checked", 0},
		{"may not ask", func(c *cloud) {
			c.errs["iam simulate-principal-policy"] = strings.Replace(denied, "UnauthorizedOperation", "AccessDenied", 1)
		}, "warn", "Not checked", 0},
		{"signed in through a role", func(c *cloud) {
			c.answers["sts get-caller-identity"] = sso
			c.answers["iam get-role"] = `{"Role":{"Arn":"arn:aws:iam::1:role/aws-reserved/Admins"}}`
		}, "pass", "make the network", 0},
		{"owner", func(c *cloud) { c.answers["sts get-caller-identity"] = `{"Account":"1","Arn":"arn:aws:iam::1:root"}` }, "pass", "owner", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			cl := ready()
			c.change(cl)
			r, by := cl.run(t, "")
			if k := by["Access"]; k.State != c.state || !strings.Contains(k.Value, c.want) || len(r.MayNot) != c.mayNot {
				t.Errorf("%+v, may not %v", k, r.MayNot)
			}
			if c.name == "signed in through a role" && !strings.Contains(strings.Join(cl.asked, "\n"), "--policy-source-arn arn:aws:iam::1:role/aws-reserved/Admins") {
				t.Error("asked about the wrong login")
			}
		})
	}
}

var names = regexp.MustCompile(`(?m)(ec2|iam|account|service-quotas) ([a-z][a-z-]+)`)

// right is the permission a command needs.
func right(service, verb string) string {
	s := strings.ReplaceAll(service, "-", "")
	for _, w := range strings.Split(verb, "-") {
		if w == "aws" {
			w = "AWS"
		}
		s2 := strings.ToUpper(w[:1]) + w[1:]
		if !strings.Contains(s, ":") {
			s += ":"
		}
		s += s2
	}
	return s
}

// rightsKnown fails when a command was run, or given to an admin, that no
// role allows.
func rightsKnown(t *testing.T, c *cloud, r *Report) {
	t.Helper()
	has := func(lists ...[]string) map[string]bool {
		m := map[string]bool{}
		for _, l := range lists {
			for _, v := range l {
				m[v] = true
			}
		}
		return m
	}
	look, change := has(lookRights), has(prepareRights, sourceRights, undoRights, adminOnly)
	for _, line := range c.asked {
		if f := strings.Fields(line); f[0] != "sts" && !look[right(f[0], f[1])] {
			t.Errorf("the look role may not run %s %s", f[0], f[1])
		}
	}
	for _, k := range r.Checks {
		for _, l := range append(append([]string{}, k.Fix...), k.Undo...) {
			if !strings.HasPrefix(l, "  aws ") {
				continue
			}
			m := names.FindStringSubmatch(l)
			if m == nil || !change[right(m[1], m[2])] {
				t.Errorf("no role may run %s", l)
			}
		}
	}
}

func TestRoles(t *testing.T) {
	c := peered()
	var acc *Account
	set := c.set
	c.set = func(a *Account) { set(a); acc = a }
	r, _ := c.run(t, "shop")
	dir := t.TempDir()
	if _, err := acc.WriteRoles(r, dir); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) != 8 {
		t.Errorf("%v", files)
	}
	for _, f := range files {
		b, _ := os.ReadFile(f)
		var p struct {
			Statement []struct {
				Effect    string
				Action    []string
				Condition map[string]map[string]string
			}
		}
		if err := json.Unmarshal(b, &p); err != nil || len(p.Statement) != 1 {
			t.Fatalf("%s: %v", f, err)
		}
		n, s := filepath.Base(f), p.Statement[0]
		changes := false
		for _, a := range s.Action {
			if strings.Contains(a, "*") {
				t.Errorf("%s allows %s", n, a)
			}
			verb := a[strings.Index(a, ":")+1:]
			reads := strings.HasPrefix(verb, "Describe") || strings.HasPrefix(verb, "Get") || strings.HasPrefix(verb, "List") || verb == "SimulatePrincipalPolicy" || verb == "AssumeRole"
			changes = changes || !reads
			if (strings.HasPrefix(verb, "Delete") || strings.HasPrefix(verb, "Revoke")) && !strings.Contains(n, "undo") {
				t.Errorf("%s may delete: %s", n, a)
			}
		}
		if strings.Contains(n, "look") && changes {
			t.Errorf("%s may change something", n)
		}
		want := Region
		if strings.Contains(n, "source") {
			want = "eu-west-1"
		}
		if changes && s.Condition["StringEquals"]["aws:RequestedRegion"] != want {
			t.Errorf("%s is not held to %s", n, want)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "roles.md"))
	for _, w := range []string{"--profile shop --region us-east-1 iam create-role --role-name komolos-look", "--profile old --region us-east-1 iam create-role --role-name komolos-source-open", "file://komolos-source-trust.json", "arn:aws:iam::210987654321:role/komolos-source-open", "iam delete-role --role-name komolos-undo"} {
		if !strings.Contains(string(b), w) {
			t.Errorf("no %q in:\n%s", w, b)
		}
	}
}

func TestACLOrder(t *testing.T) {
	e := func(n int, act, cidr string, from, to int) aclEntry {
		return aclEntry{RuleNumber: n, Protocol: "6", RuleAction: act, CidrBlock: cidr, PortRange: &struct{ From, To int }{from, to}}
	}
	for _, c := range []struct {
		name  string
		rules []aclEntry
		want  answer
	}{
		{"nothing", nil, no},
		{"allow first", []aclEntry{e(200, "deny", "0.0.0.0/0", 1, 65535), e(100, "allow", "10.0.0.0/8", 5432, 5432)}, yes},
		{"deny first", []aclEntry{e(100, "deny", "10.0.0.0/8", 5432, 5432), e(200, "allow", "0.0.0.0/0", 1, 65535)}, no},
		{"deny for part", []aclEntry{e(100, "deny", "10.0.1.0/28", 5432, 5432), e(200, "allow", "0.0.0.0/0", 1, 65535)}, partly},
		{"other port", []aclEntry{e(100, "deny", "0.0.0.0/0", 22, 22), e(200, "allow", "0.0.0.0/0", 1, 65535)}, yes},
	} {
		if got := aclAllows(c.rules, false, "10.0.1.0/24", 5432, 5432); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}
