package compute_test

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/AmbientWare/lazycloud/internal/compute"
	"github.com/AmbientWare/lazycloud/internal/compute/ec2fake"
)

const platformAccessKey = "AKIAPLATFORM0000TEST"

func emulatorFleet(e *ec2fake.Emulator, f compute.Fleet) compute.Fleet {
	f.AWS = aws.Config{
		Region:      "us-east-2",
		Credentials: credentials.NewStaticCredentialsProvider(platformAccessKey, "platform-secret", ""),
		Retryer:     func() aws.Retryer { return aws.NopRetryer{} },
	}
	f.Endpoints = compute.Endpoints{EC2: e.URL(), STS: e.URL(), CloudFormation: e.URL(), ServiceQuotas: e.URL(), IAM: e.URL()}
	return f
}

func dropped() ec2fake.Reply { return ec2fake.Reply{} }

func runInstancesReply(instanceID, instanceType, zone string) ec2fake.Reply {
	return ec2fake.OK(fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<RunInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/">
  <requestId>req-0000</requestId>
  <reservationId>r-0f00000000000000a</reservationId>
  <ownerId>111122223333</ownerId>
  <groupSet/>
  <instancesSet>
    <item>
      <instanceId>%s</instanceId>
      <imageId>ami-0abcdef1234567890</imageId>
      <instanceState><code>0</code><name>pending</name></instanceState>
      <instanceType>%s</instanceType>
      <placement><availabilityZone>%s</availabilityZone><tenancy>default</tenancy></placement>
    </item>
  </instancesSet>
</RunInstancesResponse>`, ec2fake.Esc(instanceID), ec2fake.Esc(instanceType), ec2fake.Esc(zone)))
}

func terminateInstancesReply(call ec2fake.Call) ec2fake.Reply {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<TerminateInstancesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><instancesSet>`)
	for _, id := range ec2fake.List(call.Form, "InstanceId") {
		fmt.Fprintf(&b, `<item><instanceId>%s</instanceId><currentState><code>32</code><name>shutting-down</name></currentState>`+
			`<previousState><code>16</code><name>running</name></previousState></item>`, ec2fake.Esc(id))
	}
	b.WriteString(`</instancesSet></TerminateInstancesResponse>`)
	return ec2fake.OK(b.String())
}

func assumeRoleReply(accessKey, roleARN, session string) ec2fake.Reply {
	account := strings.Split(roleARN, ":")[4]
	role := roleNameOf(roleARN)
	return ec2fake.OK(fmt.Sprintf(`<AssumeRoleResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <AssumeRoleResult>
    <AssumedRoleUser>
      <AssumedRoleId>AROA3XFRBF535EXAMPLE:%[4]s</AssumedRoleId>
      <Arn>arn:aws:sts::%[2]s:assumed-role/%[3]s/%[4]s</Arn>
    </AssumedRoleUser>
    <Credentials>
      <AccessKeyId>%[1]s</AccessKeyId>
      <SecretAccessKey>assumed-secret</SecretAccessKey>
      <SessionToken>assumed-session-token</SessionToken>
      <Expiration>%[5]s</Expiration>
    </Credentials>
  </AssumeRoleResult>
  <ResponseMetadata><RequestId>req-0000</RequestId></ResponseMetadata>
</AssumeRoleResponse>`, ec2fake.Esc(accessKey), ec2fake.Esc(account), ec2fake.Esc(role), ec2fake.Esc(session), time.Now().Add(time.Hour).UTC().Format(time.RFC3339)))
}

func callerIdentityReply(account, arn, userID string) ec2fake.Reply {
	return ec2fake.OK(fmt.Sprintf(`<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/">
  <GetCallerIdentityResult>
    <Arn>%s</Arn>
    <UserId>%s</UserId>
    <Account>%s</Account>
  </GetCallerIdentityResult>
  <ResponseMetadata><RequestId>req-0000</RequestId></ResponseMetadata>
</GetCallerIdentityResponse>`, ec2fake.Esc(arn), ec2fake.Esc(userID), ec2fake.Esc(account)))
}

type cfnStack struct {
	Name         string
	ID           string
	Status       string
	StatusReason string
	Outputs      map[string]string
	RetainsRole  bool
}

func describeStacksReply(s cfnStack) ec2fake.Reply {
	var b strings.Builder
	fmt.Fprintf(&b, `<DescribeStacksResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><DescribeStacksResult><Stacks><member>`+
		`<StackName>%s</StackName><StackId>%s</StackId><StackStatus>%s</StackStatus><StackStatusReason>%s</StackStatusReason><CreationTime>2026-09-30T12:00:00Z</CreationTime><Outputs>`,
		ec2fake.Esc(s.Name), ec2fake.Esc(s.ID), ec2fake.Esc(s.Status), ec2fake.Esc(s.StatusReason))
	keys := make([]string, 0, len(s.Outputs))
	for k := range s.Outputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, `<member><OutputKey>%s</OutputKey><OutputValue>%s</OutputValue></member>`, ec2fake.Esc(k), ec2fake.Esc(s.Outputs[k]))
	}
	b.WriteString(`</Outputs></member></Stacks></DescribeStacksResult><ResponseMetadata><RequestId>req-0000</RequestId></ResponseMetadata></DescribeStacksResponse>`)
	return ec2fake.OK(b.String())
}

// describeStackEventsReply is CloudFormation's DescribeStackEvents answer for
// a stack whose create failed and rolled back, newest first, as recorded on
// 2026-10-17 in default-test for stack lazycloud-connection-rbcheck61609-g1:
// the create failed pre-deployment validation and rolled back within six
// seconds.
func describeStackEventsReply(s cfnStack) ec2fake.Reply {
	events := [][3]string{
		{"ROLLBACK_COMPLETE", "", "2026-10-17T18:27:04.621Z"},
		{"ROLLBACK_IN_PROGRESS", "Validation failure detected. See the operation's FAILED event for details.", "2026-10-17T18:27:03.160Z"},
		{"CREATE_FAILED", "Validation failed with 1 error(s). Call DescribeEvents to retrieve the full list of issues with resource and property details, resolve each error, then retry the operation.", "2026-10-17T18:27:02.907Z"},
		{"CREATE_IN_PROGRESS", "User Initiated", "2026-10-17T18:26:58.796Z"},
	}
	var b strings.Builder
	b.WriteString(`<DescribeStackEventsResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><DescribeStackEventsResult><StackEvents>`)
	for i, e := range events {
		fmt.Fprintf(&b, `<member><EventId>event-%d</EventId><StackName>%s</StackName><StackId>%s</StackId><LogicalResourceId>%s</LogicalResourceId>`+
			`<ResourceType>AWS::CloudFormation::Stack</ResourceType><ResourceStatus>%s</ResourceStatus><ResourceStatusReason>%s</ResourceStatusReason><Timestamp>%s</Timestamp></member>`,
			i, ec2fake.Esc(s.Name), ec2fake.Esc(s.ID), ec2fake.Esc(s.Name), e[0], ec2fake.Esc(e[1]), e[2])
	}
	b.WriteString(`</StackEvents></DescribeStackEventsResult><ResponseMetadata><RequestId>req-0000</RequestId></ResponseMetadata></DescribeStackEventsResponse>`)
	return ec2fake.OK(b.String())
}

func deleteStackReply() ec2fake.Reply {
	return ec2fake.OK(`<DeleteStackResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><ResponseMetadata><RequestId>req-0000</RequestId></ResponseMetadata></DeleteStackResponse>`)
}

func describeImagesReply(ids ...string) ec2fake.Reply {
	var b strings.Builder
	b.WriteString(`<DescribeImagesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><imagesSet>`)
	for _, id := range ids {
		fmt.Fprintf(&b, `<item><imageId>%s</imageId><imageOwnerId>111122223333</imageOwnerId><imageState>available</imageState></item>`, ec2fake.Esc(id))
	}
	b.WriteString(`</imagesSet></DescribeImagesResponse>`)
	return ec2fake.OK(b.String())
}

func modifyImageAttributeReply() ec2fake.Reply {
	return ec2fake.OK(`<ModifyImageAttributeResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-0000</requestId><return>true</return></ModifyImageAttributeResponse>`)
}
