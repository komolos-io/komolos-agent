package estate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/komolos-io/komolos-agent/internal/sessions"
)

// AWS: for each account the logins on this machine reach (read once, even
// when several profiles reach it), every region the account has enabled is
// read for RDS instances and clusters, then CloudWatch for the last three
// hours of each one's CPU, connections, storage and input/output. Every
// call is a describe-, get- or list- call: awsReadOnly refuses any other.

// awsReadOnly is the guard on every AWS command.
func awsReadOnly(args []string) bool {
	if len(args) < 2 {
		return false
	}
	for _, p := range []string{"describe-", "get-", "list-"} {
		if strings.HasPrefix(args[1], p) {
			return true
		}
	}
	return false
}

func (e Env) aws(ctx context.Context, profile, region string, into any, args ...string) (string, error) {
	if !awsReadOnly(args) {
		return "", fmt.Errorf("refused: aws %s is not a read-only call", strings.Join(args, " "))
	}
	full := append([]string{}, args...)
	if profile != "" {
		full = append(full, "--profile", profile)
	}
	if region != "" {
		full = append(full, "--region", region)
	}
	full = append(full, "--output", "json", "--no-cli-pager")
	b, line, err := e.run(ctx, "", "aws", full...)
	if err != nil {
		return line, err
	}
	if into != nil {
		if err := json.Unmarshal(b, into); err != nil {
			return line, fmt.Errorf("the answer to %s could not be read", args[1])
		}
	}
	return line, nil
}

// awsFailure sorts an AWS CLI error into what the screen says.
func awsFailure(msg string) (state, note string) {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "expired"), strings.Contains(low, "unable to locate credentials"),
		strings.Contains(low, "invalidclienttokenid"), strings.Contains(low, "security token included in the request is invalid"),
		strings.Contains(low, "sso session"), strings.Contains(low, "aws login"), strings.Contains(low, "error loading sso token"):
		return SignIn, "the login was refused: " + firstLine(msg)
	case strings.Contains(low, "could not connect to the endpoint"), strings.Contains(low, "connect timeout"),
		strings.Contains(low, "name resolution"), strings.Contains(low, "getaddrinfo"):
		return Failed, "AWS did not answer from here: " + firstLine(msg)
	case strings.Contains(low, "accessdenied"), strings.Contains(low, "not authorized"), strings.Contains(low, "unauthorizedoperation"):
		return Partial, "this login may not read it: " + firstLine(msg)
	}
	return Failed, firstLine(msg)
}

type rdsInstance struct {
	DBInstanceIdentifier string
	DBInstanceClass      string
	Engine               string
	EngineVersion        string
	DBInstanceStatus     string
	Endpoint             *struct {
		Address string
		Port    int
	}
	AllocatedStorage                      int
	MaxAllocatedStorage                   int
	StorageType                           string
	Iops                                  int
	MultiAZ                               bool
	AvailabilityZone                      string
	DBClusterIdentifier                   string
	PubliclyAccessible                    bool
	MasterUsername                        string
	DBName                                string
	MasterUserSecret                      *struct{ SecretArn string }
	IAMDatabaseAuthenticationEnabled      bool
	StorageEncrypted                      bool
	InstanceCreateTime                    time.Time
	BackupRetentionPeriod                 int
	DeletionProtection                    bool
	ReadReplicaSourceDBInstanceIdentifier string
	ReadReplicaDBInstanceIdentifiers      []string
	DBSubnetGroup                         *struct{ VpcId string }
}

type rdsCluster struct {
	DBClusterIdentifier              string
	Engine                           string
	EngineVersion                    string
	EngineMode                       string
	Status                           string
	Endpoint                         string
	ReaderEndpoint                   string
	Port                             int
	MultiAZ                          bool
	MasterUsername                   string
	DatabaseName                     string
	MasterUserSecret                 *struct{ SecretArn string }
	IAMDatabaseAuthenticationEnabled bool
	StorageEncrypted                 bool
	ClusterCreateTime                time.Time
	BackupRetentionPeriod            int
	AvailabilityZones                []string
	DBClusterMembers                 []struct {
		DBInstanceIdentifier string
		IsClusterWriter      bool
	}
	ServerlessV2ScalingConfiguration *struct{ MinCapacity, MaxCapacity float64 }
}

// rdsEngine maps RDS engine names to this package's.
func rdsEngine(e string) string {
	switch {
	case e == "postgres", e == "aurora-postgresql":
		return "postgresql"
	case e == "mysql", e == "aurora-mysql", e == "aurora":
		return "mysql"
	case e == "mariadb":
		return "mariadb"
	case strings.HasPrefix(e, "oracle"):
		return "oracle"
	case strings.HasPrefix(e, "sqlserver"):
		return "sqlserver"
	}
	return e
}

func yes(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func awsLogin(engine, user, db string, secret *struct{ SecretArn string }, iam bool, profile, region string) Login {
	l := Login{User: user, Database: db}
	if l.Database == "" && engine == "postgresql" {
		l.Database = "postgres"
	}
	if secret != nil && secret.SecretArn != "" {
		l.PasswordIn = "AWS Secrets Manager"
		l.Secret = &SecretRef{Kind: AWS, Profile: profile, Region: region, ARN: secret.SecretArn}
	}
	if iam {
		l.PasswordIn = strings.TrimPrefix(l.PasswordIn+", or IAM sign-in", ", ")
	}
	l.TLS = "RDS offers TLS"
	return l
}

// rdsDatabases turns one region's answers into databases.
func rdsDatabases(insts []rdsInstance, clusters []rdsCluster, profile, account, region string, now time.Time) []Database {
	var out []Database
	place := func(workload string) Place {
		return Place{Kind: AWS, Login: profile, Account: account, Region: region, Workload: workload}
	}
	inCluster := map[string]string{}
	byID := map[string]rdsInstance{}
	for _, i := range insts {
		byID[i.DBInstanceIdentifier] = i
	}
	for _, c := range clusters {
		engine := rdsEngine(c.Engine)
		kind := "Aurora cluster"
		if !strings.HasPrefix(c.Engine, "aurora") {
			kind = "Multi-AZ DB cluster"
		}
		if c.EngineMode == "serverless" || c.ServerlessV2ScalingConfiguration != nil {
			kind += " (serverless)"
		}
		d := Database{
			ID: "aws:" + account + "/" + region + "/cluster/" + c.DBClusterIdentifier, Engine: engine, Version: c.EngineVersion,
			Name: c.DBClusterIdentifier, Kind: kind, Status: c.Status, Healthy: c.Status == "available", Seen: now,
			Place: place("cluster/" + c.DBClusterIdentifier),
			How:   []string{"RDS describe-db-clusters: engine " + c.Engine},
			Route: Route{Host: c.Endpoint, Port: c.Port},
			Login: awsLogin(engine, c.MasterUsername, c.DatabaseName, c.MasterUserSecret, c.IAMDatabaseAuthenticationEnabled, profile, region),
		}
		var members []string
		var class string
		for _, m := range c.DBClusterMembers {
			inCluster[m.DBInstanceIdentifier] = c.DBClusterIdentifier
			n := m.DBInstanceIdentifier
			if m.IsClusterWriter {
				n += " (writer)"
				if i, ok := byID[m.DBInstanceIdentifier]; ok {
					class = i.DBInstanceClass
					d.Place.Zone = i.AvailabilityZone
					if i.DBSubnetGroup != nil {
						d.Place.Network = i.DBSubnetGroup.VpcId
					}
					pub := i.PubliclyAccessible
					d.Route.Public = &pub
				}
			}
			members = append(members, n)
		}
		if class != "" {
			d.Facts = append(d.Facts, Fact{"Class", class, -1})
		}
		if s := c.ServerlessV2ScalingConfiguration; s != nil {
			d.Facts = append(d.Facts, Fact{"Capacity", fmt.Sprintf("%.1f to %.1f ACU", s.MinCapacity, s.MaxCapacity), -1})
		}
		d.Facts = append(d.Facts, Fact{"Instances", strings.Join(members, ", "), -1})
		if strings.HasPrefix(c.Engine, "aurora") {
			d.Facts = append(d.Facts, Fact{"Storage", "grows as needed (Aurora)", -1})
		}
		d.Facts = append(d.Facts,
			Fact{"Endpoint", fmt.Sprintf("%s:%d", c.Endpoint, c.Port), -1},
			Fact{"Readers", c.ReaderEndpoint, -1},
			Fact{"Zones", strings.Join(c.AvailabilityZones, ", "), -1},
			Fact{"Encrypted", yes(c.StorageEncrypted), -1},
			Fact{"Backups", fmt.Sprintf("%d days", c.BackupRetentionPeriod), -1})
		if !c.ClusterCreateTime.IsZero() {
			d.Facts = append(d.Facts, Fact{"Age", Age(now.Sub(c.ClusterCreateTime)), -1})
		}
		out = append(out, d)
	}
	for _, i := range insts {
		if _, ok := inCluster[i.DBInstanceIdentifier]; ok && i.DBClusterIdentifier != "" {
			continue // shown as part of its cluster
		}
		engine := rdsEngine(i.Engine)
		kind := "RDS instance"
		if i.ReadReplicaSourceDBInstanceIdentifier != "" {
			kind = "RDS read replica"
		}
		d := Database{
			ID: "aws:" + account + "/" + region + "/" + i.DBInstanceIdentifier, Engine: engine, Version: i.EngineVersion,
			Name: i.DBInstanceIdentifier, Kind: kind, Status: i.DBInstanceStatus, Healthy: i.DBInstanceStatus == "available", Seen: now,
			Place: place("rds/" + i.DBInstanceIdentifier),
			How:   []string{"RDS describe-db-instances: engine " + i.Engine},
			Login: awsLogin(engine, i.MasterUsername, i.DBName, i.MasterUserSecret, i.IAMDatabaseAuthenticationEnabled, profile, region),
		}
		d.Place.Zone = i.AvailabilityZone
		if i.DBSubnetGroup != nil {
			d.Place.Network = i.DBSubnetGroup.VpcId
		}
		if i.Endpoint != nil {
			d.Route = Route{Host: i.Endpoint.Address, Port: i.Endpoint.Port}
		}
		pub := i.PubliclyAccessible
		d.Route.Public = &pub
		d.SizeBytes, d.SizeKind = int64(i.AllocatedStorage)<<30, "allocated"
		st := fmt.Sprintf("%d GiB %s", i.AllocatedStorage, i.StorageType)
		if i.Iops > 0 {
			st += fmt.Sprintf(", %d IOPS", i.Iops)
		}
		if i.MaxAllocatedStorage > i.AllocatedStorage {
			st += fmt.Sprintf(", grows to %d GiB", i.MaxAllocatedStorage)
		}
		d.Facts = append(d.Facts,
			Fact{"Class", i.DBInstanceClass, -1},
			Fact{"Storage", st, -1},
			Fact{"Multi-AZ", yes(i.MultiAZ), -1},
			Fact{"Zone", i.AvailabilityZone, -1})
		if d.Route.Host != "" {
			d.Facts = append(d.Facts, Fact{"Endpoint", d.Route.Address(), -1})
		}
		net := "public: " + yes(i.PubliclyAccessible)
		if d.Place.Network != "" {
			net = d.Place.Network + ", " + net
		}
		d.Facts = append(d.Facts, Fact{"Network", net, -1}, Fact{"Encrypted", yes(i.StorageEncrypted), -1},
			Fact{"Backups", fmt.Sprintf("%d days", i.BackupRetentionPeriod), -1})
		if i.ReadReplicaSourceDBInstanceIdentifier != "" {
			d.Facts = append(d.Facts, Fact{"Replica of", i.ReadReplicaSourceDBInstanceIdentifier, -1})
		}
		if len(i.ReadReplicaDBInstanceIdentifiers) > 0 {
			d.Facts = append(d.Facts, Fact{"Replicas", strings.Join(i.ReadReplicaDBInstanceIdentifiers, ", "), -1})
		}
		if !i.InstanceCreateTime.IsZero() {
			d.Facts = append(d.Facts, Fact{"Age", Age(now.Sub(i.InstanceCreateTime)), -1})
		}
		out = append(out, d)
	}
	return out
}

type awsAccount struct {
	account, arn string
	profiles     []sessions.Session
}

// scanAWS reads every AWS login: who each one is, then each account once.
func scanAWS(ctx context.Context, e Env, es *Estate, list []sessions.Session) {
	var mu sync.Mutex
	var wg sync.WaitGroup
	accounts := map[string]*awsAccount{}
	for _, s := range list {
		id := "aws:" + s.Name
		src := Source{ID: id, Kind: AWS, Name: s.Name, Detail: s.Account, State: Scanning}
		if !s.Status.Usable() {
			src.State, src.Note = SignIn, or(s.Detail, "the login has expired")
			src.Fix = strings.Join(s.SignIn, " ")
			es.setSource(src)
			continue
		}
		es.setSource(src)
		wg.Add(1)
		go func(s sessions.Session, src Source) {
			defer wg.Done()
			var who struct{ Account, Arn string }
			cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			line, err := e.aws(cctx, s.Name, s.Region, &who, "sts", "get-caller-identity")
			src.Ran = append(src.Ran, line)
			if err != nil {
				src.State, src.Note = awsFailure(err.Error())
				if src.State == SignIn {
					src.Fix = strings.Join(s.SignIn, " ")
				}
				es.setSource(src)
				return
			}
			src.Detail = "account " + who.Account
			es.setSource(src)
			mu.Lock()
			a := accounts[who.Account]
			if a == nil {
				a = &awsAccount{account: who.Account, arn: who.Arn}
				accounts[who.Account] = a
			}
			a.profiles = append(a.profiles, s)
			mu.Unlock()
		}(s, src)
	}
	wg.Wait()
	var order []string
	for k := range accounts {
		order = append(order, k)
	}
	sort.Strings(order)
	for _, k := range order {
		a := accounts[k]
		// The default profile reads it, else the first in the config; the
		// others say they reach the same.
		at := map[string]int{}
		for i, s := range list {
			at[s.Name] = i
		}
		sort.SliceStable(a.profiles, func(i, j int) bool {
			pi, pj := a.profiles[i], a.profiles[j]
			if pi.Default != pj.Default {
				return pi.Default
			}
			return at[pi.Name] < at[pj.Name]
		})
		lead := a.profiles[0]
		var names []string
		for _, p := range a.profiles {
			names = append(names, p.Name)
		}
		for _, p := range a.profiles[1:] {
			if src, ok := es.source("aws:" + p.Name); ok {
				src.State, src.Note, src.Also = Read, "the same account as "+lead.Name+", read there", []string{lead.Name}
				es.setSource(src)
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			scanAccount(ctx, e, es, lead, a.account, names[1:])
		}()
	}
	wg.Wait()
}

// scanAccount reads every enabled region of one account.
func scanAccount(ctx context.Context, e Env, es *Estate, s sessions.Session, account string, also []string) {
	id := "aws:" + s.Name
	src, _ := es.source(id)
	src.State, src.Also = Scanning, also
	start := time.Now()
	base := or(s.Region, "us-east-1")
	var regions struct{ Regions []struct{ RegionName string } }
	line, err := e.aws(ctx, s.Name, base, &regions, "ec2", "describe-regions")
	src.Ran = append(src.Ran, line)
	var names []string
	for _, r := range regions.Regions {
		names = append(names, r.RegionName)
	}
	note := ""
	if err != nil || len(names) == 0 {
		names = []string{base}
		note = "regions could not be listed, so only " + base + " was read"
		if err != nil {
			note += ": " + firstLine(err.Error())
		}
	}
	sort.Strings(names)
	es.setSource(src)

	type result struct {
		region string
		dbs    []Database
		lines  []string
		err    error
	}
	results := make(chan result, len(names))
	limit := make(chan struct{}, max(e.Parallel, 6))
	for _, r := range names {
		go func(region string) {
			limit <- struct{}{}
			defer func() { <-limit }()
			cctx, cancel := context.WithTimeout(ctx, 40*time.Second)
			defer cancel()
			var insts struct{ DBInstances []rdsInstance }
			var clus struct{ DBClusters []rdsCluster }
			l1, err := e.aws(cctx, s.Name, region, &insts, "rds", "describe-db-instances")
			if err != nil {
				results <- result{region: region, lines: []string{l1}, err: err}
				return
			}
			l2, cerr := e.aws(cctx, s.Name, region, &clus, "rds", "describe-db-clusters")
			if cerr != nil {
				clus.DBClusters = nil
			}
			results <- result{region: region, dbs: rdsDatabases(insts.DBInstances, clus.DBClusters, s.Name, account, region, time.Now()),
				lines: []string{l1, l2}}
		}(r)
	}
	var all []Database
	var failed []string
	var hardest error
	withDBs := 0
	for range names {
		r := <-results
		src.Ran = append(src.Ran, r.lines...)
		if r.err != nil {
			failed = append(failed, r.region)
			if hardest == nil || strings.Contains(strings.ToLower(r.err.Error()), "expired") {
				hardest = r.err
			}
			continue
		}
		if len(r.dbs) > 0 {
			withDBs++
		}
		all = append(all, r.dbs...)
	}
	src.Regions, src.Found, src.Took = len(names), len(all), time.Since(start)
	src.Detail = fmt.Sprintf("account %s, %d regions read, %d with databases", account, len(names)-len(failed), withDBs)
	switch {
	case len(failed) == len(names) && hardest != nil:
		src.State, src.Note = awsFailure(hardest.Error())
		if src.State == SignIn {
			src.Fix = strings.Join(s.SignIn, " ")
		}
	case len(failed) > 0:
		src.State, src.Note = Partial, fmt.Sprintf("%d regions could not be read (%s): %s", len(failed), strings.Join(first(failed, 3), ", "), firstLine(hardest.Error()))
	case note != "":
		src.State, src.Note = Partial, note
	default:
		src.State = Read
	}
	es.found(id, all)
	es.setSource(src)
	for _, d := range all {
		cloudWatch(ctx, e, es, s, d)
	}
}

func first(ss []string, n int) []string {
	if len(ss) > n {
		return append(ss[:n:n], "…")
	}
	return ss
}

// cloudWatch reads the last three hours of one database's numbers.
func cloudWatch(ctx context.Context, e Env, es *Estate, s sessions.Session, d Database) {
	dim, id := "DBInstanceIdentifier", d.Name
	metrics := [][3]string{{"cpu", "CPUUtilization", "%"}, {"connections", "DatabaseConnections", ""},
		{"free storage", "FreeStorageSpace", "bytes"}, {"read iops", "ReadIOPS", "/s"}, {"write iops", "WriteIOPS", "/s"}}
	if strings.HasPrefix(d.Place.Workload, "cluster/") {
		dim = "DBClusterIdentifier"
		metrics = [][3]string{{"cpu", "CPUUtilization", "%"}, {"connections", "DatabaseConnections", ""},
			{"volume", "VolumeBytesUsed", "bytes"}, {"read iops", "ReadIOPS", "/s"}, {"write iops", "WriteIOPS", "/s"}}
	}
	type query struct {
		Id         string
		MetricStat struct {
			Metric struct {
				Namespace  string
				MetricName string
				Dimensions []struct{ Name, Value string }
			}
			Period int
			Stat   string
		}
	}
	var qs []query
	for i, m := range metrics {
		var q query
		q.Id = fmt.Sprintf("m%d", i)
		q.MetricStat.Metric.Namespace = "AWS/RDS"
		q.MetricStat.Metric.MetricName = m[1]
		q.MetricStat.Metric.Dimensions = []struct{ Name, Value string }{{dim, id}}
		q.MetricStat.Period, q.MetricStat.Stat = 300, "Average"
		qs = append(qs, q)
	}
	body, _ := json.Marshal(qs)
	end := time.Now().UTC().Truncate(time.Minute)
	var res struct {
		MetricDataResults []struct {
			Id         string
			Timestamps []time.Time
			Values     []float64
		}
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := e.aws(cctx, s.Name, d.Place.Region, &res, "cloudwatch", "get-metric-data",
		"--start-time", end.Add(-3*time.Hour).Format(time.RFC3339), "--end-time", end.Format(time.RFC3339),
		"--metric-data-queries", string(body))
	if err != nil {
		es.update(d.ID, func(d *Database) {
			d.Facts = append(d.Facts, Fact{"Metrics", "CloudWatch not read: " + firstLine(err.Error()), -1})
		})
		return
	}
	es.update(d.ID, func(d *Database) {
		for _, r := range res.MetricDataResults {
			var i int
			fmt.Sscanf(r.Id, "m%d", &i)
			if i < 0 || i >= len(metrics) || len(r.Values) == 0 || len(r.Values) != len(r.Timestamps) {
				continue
			}
			type pt struct {
				t time.Time
				v float64
			}
			pts := make([]pt, len(r.Values))
			for k := range r.Values {
				pts[k] = pt{r.Timestamps[k], r.Values[k]}
			}
			sort.Slice(pts, func(a, b int) bool { return pts[a].t.Before(pts[b].t) })
			sr := Series{Name: metrics[i][0], Unit: metrics[i][2], Step: 5 * time.Minute, From: "CloudWatch"}
			if sr.Unit == "%" {
				sr.Max = 100
			}
			for _, p := range pts {
				sr.Points = append(sr.Points, p.v)
			}
			d.Series = append(d.Series, sr)
		}
		if free, ok := d.Metric("free storage"); ok && d.SizeBytes > 0 {
			if f, ok := free.Last(); ok {
				used := d.SizeBytes - int64(f)
				use := float64(used) / float64(d.SizeBytes)
				for k := range d.Facts {
					if d.Facts[k].Name == "Storage" {
						d.Facts[k].Value = Bytes(used) + " used of " + d.Facts[k].Value
						d.Facts[k].Use = use
					}
				}
				d.SizeBytes, d.SizeKind = used, "used"
			}
		}
		if vol, ok := d.Metric("volume"); ok {
			if v, ok := vol.Last(); ok {
				d.SizeBytes, d.SizeKind = int64(v), "used"
				for k := range d.Facts {
					if d.Facts[k].Name == "Storage" {
						d.Facts[k].Value = Bytes(int64(v)) + " used, grows as needed (Aurora)"
					}
				}
			}
		}
	})
}

// ReadSecret reads a password from where the platform keeps it, with the
// customer's own login, for one connection. It is returned to the caller
// only and never kept here.
func ReadSecret(ctx context.Context, e Env, s *SecretRef) (string, error) {
	if s == nil {
		return "", errors.New("no secret is known for this database")
	}
	if s.inline != "" {
		return s.inline, nil
	}
	switch s.Kind {
	case Kubernetes:
		args := []string{"--context", s.Context, "-n", s.Namespace, "get", "secret", s.Name, "-o", "jsonpath={.data." + strings.ReplaceAll(s.Key, ".", `\.`) + "}"}
		if e.Kubeconfig != "" {
			args = append([]string{"--kubeconfig", e.Kubeconfig}, args...)
		}
		b, _, err := e.run(ctx, "", "kubectl", args...)
		if err != nil {
			return "", fmt.Errorf("the secret could not be read: %s", firstLine(err.Error()))
		}
		return decodeB64(strings.TrimSpace(string(b)))
	case AWS:
		var v struct{ SecretString string }
		if _, err := e.aws(ctx, s.Profile, s.Region, &v, "secretsmanager", "get-secret-value", "--secret-id", s.ARN); err != nil {
			return "", fmt.Errorf("the secret could not be read: %s", firstLine(err.Error()))
		}
		var j struct{ Password string }
		if json.Unmarshal([]byte(v.SecretString), &j) == nil && j.Password != "" {
			return j.Password, nil
		}
		return "", errors.New("the secret holds no password field")
	}
	return "", errors.New("no way to read this secret")
}
