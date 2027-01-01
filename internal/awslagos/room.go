package awslagos

import (
	"context"
	"fmt"
	"math"
	"strings"
)

const (
	addressCode = "L-0263D0A3" // "EC2-VPC Elastic IPs"
	peeringCode = "L-7E9ECCDB" // "Active VPC peering connections per VPC"

	// gp2 is the disk type Lagos has. Its limit is found by name, which AWS
	// documents; the code is not.
	gp2Name = "Storage for General Purpose SSD (gp2) volumes, in TiB"

	// fewGB is where disk room starts to get in the way of a move.
	fewGB = 500
)

// quota reads one limit by its code: the account's own, or AWS's default.
func (a *Account) quota(ctx context.Context, service, code string) (float64, error) {
	var q struct{ Quota struct{ Value float64 } }
	args := []string{"--service-code", service, "--quota-code", code}
	err := a.call(ctx, &q, Region, append([]string{"service-quotas", "get-service-quota"}, args...)...)
	if err != nil && classify(err).code == "NoSuchResourceException" { // never changed: the default applies
		err = a.call(ctx, &q, Region, append([]string{"service-quotas", "get-aws-default-service-quota"}, args...)...)
	}
	return q.Quota.Value, err
}

// quotaNamed finds a limit by its name.
func (a *Account) quotaNamed(ctx context.Context, service, name string) (code string, value float64, err error) {
	for _, list := range []string{"list-service-quotas", "list-aws-default-service-quotas"} {
		var q struct {
			Quotas []struct {
				QuotaCode, QuotaName string
				Value                float64
			}
		}
		if err := a.call(ctx, &q, Region, "service-quotas", list, "--service-code", service); err != nil {
			return "", 0, err
		}
		for _, v := range q.Quotas {
			if v.QuotaName == name {
				return v.QuotaCode, v.Value, nil
			}
		}
	}
	return "", 0, nil
}

// more says how to get a higher limit, or that it was already asked for.
func (a *Account) more(ctx context.Context, service, code string, want int, hint string) []string {
	var asked [][]any
	err := a.call(ctx, &asked, Region, "service-quotas", "list-requested-service-quota-change-history-by-quota",
		"--service-code", service, "--quota-code", code, "--query", "RequestedQuotas[].[Status,DesiredValue]")
	if err == nil {
		open := 0
		for _, r := range asked {
			if len(r) != 2 || r[0] != "PENDING" && r[0] != "CASE_OPENED" {
				continue
			}
			if v, ok := r[1].(float64); ok {
				open = max(open, int(v))
			}
		}
		switch {
		case open >= want:
			return []string{fmt.Sprintf("%d was already asked for. AWS has not answered yet; it can take days.", open)}
		case open > 0:
			return []string{fmt.Sprintf("%d was already asked for and is waiting for AWS, but %d is needed. Ask for it in that request's support case.", open, want)}
		}
	}
	first := "Ask AWS for more now; it can take days."
	if hint != "" {
		first += " " + hint
	}
	return []string{first, a.command(Region, fmt.Sprintf("service-quotas request-service-quota-increase --service-code %s --quota-code %s --desired-value %d", service, code, want))}
}

// room: how much disk and how many fixed public addresses are left.
func (a *Account) room(ctx context.Context) (Check, bool) {
	code, tib, err := a.quotaNamed(ctx, "ebs", gp2Name)
	if err != nil {
		return classify(err).soft("servicequotas:ListServiceQuotas"), true
	}
	var gb float64
	if err := a.call(ctx, &gb, Region, "ec2", "describe-volumes", "--filters", "Name=volume-type,Values=gp2", "--query", "sum(Volumes[].Size)"); err != nil {
		return classify(err).soft("ec2:DescribeVolumes"), true
	}
	addresses, err := a.quota(ctx, "ec2", addressCode)
	if err != nil {
		return classify(err).soft("servicequotas:GetServiceQuota"), true
	}
	var used float64
	if err := a.call(ctx, &used, Region, "ec2", "describe-addresses", "--query", "length(Addresses)"); err != nil {
		return classify(err).soft("ec2:DescribeAddresses"), true
	}

	out := pass("")
	worse := func(c Check) {
		if out.State != "fail" {
			out.State, out.Mark = c.State, c.Mark
		}
		out.Fix = append(out.Fix, c.Fix...)
	}
	var v []string
	if code == "" {
		v = append(v, "AWS lists no disk limit: not checked")
		worse(warn(""))
	} else {
		left := tib*1024 - gb
		s := fmt.Sprintf("%s of disk left", size(max(left, 0)))
		switch {
		case a.DiskGB > 0 && left < float64(a.DiskGB):
			s += ", " + size(float64(a.DiskGB)) + " needed"
			worse(fail("", a.more(ctx, "ebs", code, int(math.Ceil((gb+float64(a.DiskGB))/1024)), "")...))
		case a.DiskGB > 0:
			s += ", " + size(float64(a.DiskGB)) + " needed"
		case left < fewGB:
			worse(warn("", a.more(ctx, "ebs", code, int(tib)+1, "It is counted in TiB:")...))
		}
		v = append(v, s)
	}
	free := max(int(addresses-used), 0)
	s := fmt.Sprintf("%d fixed public addresses left", free)
	if free == 1 {
		s = "1 fixed public address left"
	}
	if free == 0 {
		s = "no fixed public address left"
		worse(warn("", append([]string{"Only needed when something outside connects to the server."}, a.more(ctx, "ec2", addressCode, int(addresses)+1, "")...)...))
	}
	out.Value = strings.Join(append(v, s), "; ")
	return out, true
}

func size(gb float64) string {
	if gb >= 1024 {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", math.Floor(gb/1024*10)/10), ".0") + " TiB"
	}
	return fmt.Sprintf("%.0f GiB", math.Floor(gb))
}
