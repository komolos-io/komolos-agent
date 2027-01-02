package awslagos

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Each job has its own rights, so nobody has to hand out more than the job in
// hand needs. Look is every call this package makes.
var (
	lookRights = []string{
		"account:GetRegionOptStatus",
		"ec2:DescribeAddresses", "ec2:DescribeAvailabilityZones", "ec2:DescribeInstanceTypeOfferings", "ec2:DescribeInstances",
		"ec2:DescribeInternetGateways", "ec2:DescribeNetworkAcls", "ec2:DescribeNetworkInterfaces", "ec2:DescribeRegions",
		"ec2:DescribeRouteTables", "ec2:DescribeSecurityGroupRules", "ec2:DescribeSubnets", "ec2:DescribeVolumes",
		"ec2:DescribeVpcPeeringConnections", "ec2:DescribeVpcs",
		"iam:GetRole", "iam:SimulatePrincipalPolicy",
		"servicequotas:GetAWSDefaultServiceQuota", "servicequotas:GetServiceQuota", "servicequotas:ListAWSDefaultServiceQuotas",
		"servicequotas:ListRequestedServiceQuotaChangeHistoryByQuota", "servicequotas:ListServiceQuotas",
	}
	// prepareRights make the network and the server in Lagos.
	prepareRights = []string{
		"ec2:AcceptVpcPeeringConnection", "ec2:AttachInternetGateway", "ec2:AuthorizeSecurityGroupIngress", "ec2:CreateDefaultVpc",
		"ec2:CreateInternetGateway", "ec2:CreateNetworkAclEntry", "ec2:CreateRoute", "ec2:CreateSecurityGroup", "ec2:CreateSubnet",
		"ec2:CreateVpc", "ec2:CreateVpcPeeringConnection", "ec2:ReplaceRoute", "ec2:RunInstances",
		"servicequotas:RequestServiceQuotaIncrease",
	}
	// sourceRights open the source's side to Lagos, and nothing else there.
	sourceRights = []string{
		"ec2:AcceptVpcPeeringConnection", "ec2:AuthorizeSecurityGroupIngress", "ec2:CreateNetworkAclEntry", "ec2:CreateRoute", "ec2:ReplaceRoute",
	}
	// undoRights take the above back. Apart, because they delete.
	undoRights = []string{
		"ec2:DeleteNetworkAclEntry", "ec2:DeleteRoute", "ec2:DeleteVpc", "ec2:DeleteVpcPeeringConnection", "ec2:RevokeSecurityGroupIngress",
	}
	// adminOnly is done once and has no undo that the account can do itself,
	// so no role gets it.
	adminOnly = []string{"account:EnableRegion", "ec2:ModifyAvailabilityZoneGroup"}
)

// access: may this login run the commands itself. That it may not is fine,
// and for a login that only checks, right.
func (a *Account) access(ctx context.Context) (Check, bool) {
	who := a.report.Identity
	switch {
	case strings.HasSuffix(who, ":root"):
		return pass("the owner may do everything"), true
	case strings.Contains(who, ":assumed-role/"):
		// IAM wants the role, and a sign-in's name leaves out its path.
		name := strings.Split(who[strings.Index(who, ":assumed-role/"):], "/")[1]
		var r struct{ Role struct{ Arn string } }
		if err := a.call(ctx, &r, home, "iam", "get-role", "--role-name", name); err != nil {
			return classify(err).soft("iam:GetRole"), true
		}
		who = r.Role.Arn
	case !strings.Contains(who, ":user/"):
		return warn("Not checked: IAM can't say it for this kind of login."), true
	}
	var got [][]string
	args := append([]string{"iam", "simulate-principal-policy", "--policy-source-arn", who, "--action-names"}, prepareRights...)
	args = append(args, "--context-entries", "ContextKeyName=aws:RequestedRegion,ContextKeyValues="+Region+",ContextKeyType=string",
		"--query", "EvaluationResults[].[EvalActionName,EvalDecision]")
	if err := a.call(ctx, &got, home, args...); err != nil {
		return classify(err).soft("iam:SimulatePrincipalPolicy"), true
	}
	may := map[string]bool{}
	for _, r := range got {
		if len(r) == 2 && r[1] == "allowed" {
			may[r[0]] = true
		}
	}
	if len(got) == 0 {
		return warn("Not checked: IAM gave no answer."), true
	}
	for _, r := range prepareRights {
		if !may[r] {
			a.report.MayNot = append(a.report.MayNot, r)
		}
	}
	switch n := a.report.MayNot; {
	case len(n) == 0:
		return pass("may look, and make the network and server"), true
	case len(n) == len(prepareRights):
		return pass("may look only. An admin runs the commands"), true
	case len(n) <= 2:
		return pass("may look and prepare, except " + strings.Join(n, ", ")), true
	default:
		return pass(fmt.Sprintf("may not: %s and %d more. An admin runs those", n[0], len(n)-1)), true
	}
}

type statement struct {
	Sid       string
	Effect    string
	Principal map[string]string `json:",omitempty"`
	Action    []string
	Resource  string         `json:",omitempty"`
	Condition map[string]any `json:",omitempty"`
}

func policy(s ...statement) []byte {
	b, _ := json.MarshalIndent(struct {
		Version   string
		Statement []statement
	}{"2012-10-17", s}, "", "  ")
	return append(b, '\n')
}

func inRegion(r string) map[string]any {
	return map[string]any{"StringEquals": map[string]string{"aws:RequestedRegion": r}}
}

// WriteRoles writes a policy for each job into dir, and how an admin makes
// the roles. Nothing is sent to AWS.
func (a *Account) WriteRoles(r *Report, dir string) (string, error) {
	if r.Account == "" {
		return "", fmt.Errorf("the roles need the account's number: sign in first")
	}
	partition := "aws"
	if p := strings.Split(r.Identity, ":"); len(p) > 1 {
		partition = p[1]
	}
	trust := func(account string) []byte {
		return policy(statement{Sid: "WhoMayUseIt", Effect: "Allow", Principal: map[string]string{"AWS": "arn:" + partition + ":iam::" + account + ":root"}, Action: []string{"sts:AssumeRole"}})
	}
	type role struct {
		name, what, profile, account string
		policy                       []byte
	}
	sets := []role{
		{"komolos-look", "Reads. All that this check needs.", a.Profile, r.Account, policy(statement{Sid: "Look", Effect: "Allow", Action: lookRights, Resource: "*"})},
		{"komolos-prepare", "Makes the network and the server, in Cape Town and Lagos only.", a.Profile, r.Account,
			policy(statement{Sid: "Prepare", Effect: "Allow", Action: prepareRights, Resource: "*", Condition: inRegion(Region)})},
		{"komolos-undo", "Deletes what was made, in Cape Town and Lagos only. Make it when you need it.", a.Profile, r.Account,
			policy(statement{Sid: "Undo", Effect: "Allow", Action: undoRights, Resource: "*", Condition: inRegion(Region)})},
	}
	files := map[string][]byte{"komolos-trust.json": trust(r.Account)}
	if s := r.Source; s != nil {
		login, region := a.sourceLogin(), s.Region
		look := []string{}
		for _, v := range lookRights {
			if strings.HasPrefix(v, "ec2:") {
				look = append(look, v)
			}
		}
		if s.Account != r.Account {
			sets = append(sets, role{"komolos-source-look", "Reads the source's network.", login, s.Account, policy(statement{Sid: "Look", Effect: "Allow", Action: look, Resource: "*", Condition: inRegion(region)})})
			files["komolos-source-trust.json"] = trust(s.Account)
		}
		sets = append(sets,
			role{"komolos-source-open", "Lets Lagos in on the source's side. Can't touch the database itself.", login, s.Account,
				policy(statement{Sid: "Open", Effect: "Allow", Action: sourceRights, Resource: "*", Condition: inRegion(region)})},
			role{"komolos-source-undo", "Closes it again. Make it when you need it.", login, s.Account,
				policy(statement{Sid: "Undo", Effect: "Allow", Action: undoRights, Resource: "*", Condition: inRegion(region)})})
	}
	var b strings.Builder
	p := func(f string, v ...any) { fmt.Fprintf(&b, f+"\n", v...) }
	p("# Roles for a move to AWS Lagos\n")
	p("One role for each job. An admin runs the commands in this folder. Komolos runs none of them.\n")
	p("- A session lasts one hour.")
	p("- Anyone in the account who has `sts:AssumeRole` for a role can use it. To name people instead, change `Principal` in the trust file first.")
	p("- Turning Cape Town or Lagos on is in no role: %s. An admin does that once.\n", strings.Join(adminOnly, ", "))
	for _, s := range sets {
		files[s.name+".json"] = s.policy
		cmd := func(l string) string { return strings.TrimSpace(a.commandAs(s.profile, home, l)) }
		tf := "komolos-trust.json"
		if s.account != r.Account {
			tf = "komolos-source-trust.json"
		}
		from := s.profile
		if from == "" {
			from = "default"
		}
		p("## %s\n\n%s Account %s.\n", s.name, s.what, s.account)
		p("```sh\n%s\n%s\n```\n", cmd("iam create-role --role-name "+s.name+" --max-session-duration 3600 --assume-role-policy-document file://"+tf),
			cmd("iam put-role-policy --role-name "+s.name+" --policy-name "+s.name+" --policy-document file://"+s.name+".json"))
		p("Use it as a login:\n")
		p("```sh\naws configure set role_arn arn:%s:iam::%s:role/%s --profile %s\naws configure set source_profile %s --profile %s\n```\n", partition, s.account, s.name, s.name, quoted(from), s.name)
		p("Remove it:\n")
		p("```sh\n%s\n%s\n```\n", cmd("iam delete-role-policy --role-name "+s.name+" --policy-name "+s.name), cmd("iam delete-role --role-name "+s.name))
	}
	files["roles.md"] = []byte(b.String())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, "roles.md"), nil
}
