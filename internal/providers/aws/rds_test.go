package awsinv

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/komolos-io/komolos-agent/internal/inventory"
)

const rdsPage1 = `<DescribeDBInstancesResponse xmlns="http://rds.amazonaws.com/doc/2014-10-31/">
<DescribeDBInstancesResult>
 <Marker>page2</Marker>
 <DBInstances>
  <DBInstance>
   <DBInstanceIdentifier>orders-prod</DBInstanceIdentifier>
   <Engine>postgres</Engine><EngineVersion>16.4</EngineVersion>
   <DBInstanceClass>db.r6g.xlarge</DBInstanceClass><DBInstanceStatus>available</DBInstanceStatus>
   <AllocatedStorage>500</AllocatedStorage><StorageType>gp3</StorageType><MultiAZ>true</MultiAZ>
   <Endpoint><Address>orders-prod.abc.eu-west-1.rds.amazonaws.com</Address><Port>5432</Port></Endpoint>
   <DBSubnetGroup><DBSubnetGroupName>db</DBSubnetGroupName><VpcId>vpc-1</VpcId></DBSubnetGroup>
   <PubliclyAccessible>false</PubliclyAccessible><StorageEncrypted>true</StorageEncrypted>
   <BackupRetentionPeriod>7</BackupRetentionPeriod>
   <DBParameterGroups><DBParameterGroup><DBParameterGroupName>pg16-logical</DBParameterGroupName><ParameterApplyStatus>in-sync</ParameterApplyStatus></DBParameterGroup></DBParameterGroups>
  </DBInstance>
 </DBInstances>
</DescribeDBInstancesResult>
<ResponseMetadata><RequestId>1</RequestId></ResponseMetadata>
</DescribeDBInstancesResponse>`

const rdsPage2 = `<DescribeDBInstancesResponse xmlns="http://rds.amazonaws.com/doc/2014-10-31/">
<DescribeDBInstancesResult>
 <DBInstances>
  <DBInstance>
   <DBInstanceIdentifier>events-1</DBInstanceIdentifier>
   <Engine>aurora-mysql</Engine><EngineVersion>8.0.mysql_aurora.3.07.1</EngineVersion>
   <DBInstanceClass>db.r6g.large</DBInstanceClass><DBInstanceStatus>available</DBInstanceStatus>
   <AllocatedStorage>1</AllocatedStorage><DBClusterIdentifier>events</DBClusterIdentifier>
   <Endpoint><Port>3306</Port></Endpoint>
   <BackupRetentionPeriod>1</BackupRetentionPeriod>
  </DBInstance>
  <DBInstance>
   <DBInstanceIdentifier>orders-replica</DBInstanceIdentifier>
   <Engine>postgres</Engine><EngineVersion>16.4</EngineVersion>
   <ReadReplicaSourceDBInstanceIdentifier>orders-prod</ReadReplicaSourceDBInstanceIdentifier>
   <BackupRetentionPeriod>0</BackupRetentionPeriod>
  </DBInstance>
 </DBInstances>
</DescribeDBInstancesResult>
</DescribeDBInstancesResponse>`

func testConfig(endpoint string) aws.Config {
	return aws.Config{
		Region:       "eu-west-1",
		Credentials:  credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", ""),
		BaseEndpoint: aws.String(endpoint),
	}
}

func TestCollectDatabases(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		body, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(body))
		if form.Get("Action") != "DescribeDBInstances" || form.Get("Version") != "2014-10-31" {
			t.Errorf("request: %v", form)
		}
		// Signed for RDS in the right region, so real AWS would accept it.
		if auth := r.Header.Get("Authorization"); !strings.Contains(auth, "/eu-west-1/rds/aws4_request") ||
			!strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/") {
			t.Errorf("signature: %q", auth)
		}
		if form.Get("Marker") == "page2" {
			io.WriteString(w, rdsPage2)
		} else {
			io.WriteString(w, rdsPage1)
		}
	}))
	defer srv.Close()

	var dbs []inventory.ManagedDatabase
	if err := collectDatabases(context.Background(), testConfig(srv.URL), &dbs); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(dbs) != 3 {
		t.Fatalf("want 3 databases over 2 pages, got %d calls: %+v", calls, dbs)
	}
	pg := dbs[0]
	if pg.ID != "orders-prod" || pg.Engine != "postgresql" || pg.RDSEngine != "postgres" || pg.Version != "16.4" ||
		pg.AllocatedGiB != 500 || !pg.MultiAZ || pg.Port != 5432 || pg.VPCID != "vpc-1" || !pg.Encrypted ||
		pg.PubliclyAccessible || pg.BackupRetentionDays != 7 || len(pg.ParameterGroups) != 1 || pg.ParameterGroups[0] != "pg16-logical" {
		t.Errorf("postgres: %+v", pg)
	}
	if a := dbs[1]; a.Engine != "mysql" || a.RDSEngine != "aurora-mysql" || a.ClusterID != "events" || a.Port != 3306 {
		t.Errorf("aurora: %+v", a)
	}
	if r := dbs[2]; r.ReplicaOf != "orders-prod" || r.BackupRetentionDays != 0 {
		t.Errorf("replica: %+v", r)
	}
}

// A missing permission becomes a gap with RDS's own error code, like every
// other area, and is not retried.
func TestCollectDatabasesDenied(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<ErrorResponse xmlns="http://rds.amazonaws.com/doc/2014-10-31/"><Error><Type>Sender</Type><Code>AccessDenied</Code><Message>not authorized to perform: rds:DescribeDBInstances</Message></Error><RequestId>1</RequestId></ErrorResponse>`)
	}))
	defer srv.Close()

	var dbs []inventory.ManagedDatabase
	err := collectDatabases(context.Background(), testConfig(srv.URL), &dbs)
	if g := gapFrom("aws:eu-west-1", "databases", err); g.Code != "AccessDenied" {
		t.Errorf("gap: %+v (err %v)", g, err)
	}
	if calls != 1 {
		t.Errorf("a denied call must not be retried, got %d calls", calls)
	}
}

func TestRDSEndpoint(t *testing.T) {
	if e := rdsEndpoint(aws.Config{Region: "af-south-1"}); e != "https://rds.af-south-1.amazonaws.com" {
		t.Error(e)
	}
	if e := rdsEndpoint(aws.Config{Region: "cn-north-1"}); e != "https://rds.cn-north-1.amazonaws.com.cn" {
		t.Error(e)
	}
}
