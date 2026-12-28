package backup

import (
	"context"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"
	"github.com/sirupsen/logrus"
)

// route53DefaultRegion is used when no region is configured. Route53 is a
// global service, but the SDK still requires a region for endpoint resolution.
const route53DefaultRegion = "us-east-1"

// route53SyncTimeout is the longest to wait for a change to reach INSYNC.
const route53SyncTimeout = 30 * time.Minute

// newRoute53Client creates a Route53 client from the manager's AWS configuration.
func (r53 *RealRoute53Manager) newRoute53Client(ctx context.Context) (*route53.Client, error) {
	cfg := r53.config
	if cfg.Region == "" {
		cfg.Region = route53DefaultRegion
	}

	awsCfg, err := cfg.load(ctx)
	if err != nil {
		return nil, err
	}

	return route53.NewFromConfig(awsCfg), nil
}

// upsertRecord performs a ChangeResourceRecordSets UPSERT for the record and
// optionally waits for the change to reach INSYNC status.
func (r53 *RealRoute53Manager) upsertRecord(ctx context.Context, record DNSRecord) error {
	client, err := r53.newRoute53Client(ctx)
	if err != nil {
		return err
	}

	rdata, err := formatRDataValue(record)
	if err != nil {
		return err
	}

	ttl := effectiveTTL(record.TTL, 0)

	input := &route53.ChangeResourceRecordSetsInput{
		HostedZoneId: aws.String(r53.zoneID),
		ChangeBatch: &types.ChangeBatch{
			Comment: aws.String("siprec-server failover update"),
			Changes: []types.Change{
				{
					Action: types.ChangeActionUpsert,
					ResourceRecordSet: &types.ResourceRecordSet{
						Name: aws.String(dnsFQDN(record.Name)),
						Type: types.RRType(record.Type),
						TTL:  aws.Int64(int64(ttl)),
						ResourceRecords: []types.ResourceRecord{
							{Value: aws.String(rdata)},
						},
					},
				},
			},
		},
	}

	output, err := client.ChangeResourceRecordSets(ctx, input)
	if err != nil {
		return fmt.Errorf("Route53 change request failed: %w", err)
	}

	changeID := aws.ToString(output.ChangeInfo.Id)
	r53.logger.WithFields(logrus.Fields{
		"change_id": changeID,
		"status":    output.ChangeInfo.Status,
		"name":      record.Name,
		"type":      record.Type,
	}).Info("Route53 change submitted")

	if r53.WaitForSync {
		err = route53.NewResourceRecordSetsChangedWaiter(client).Wait(ctx, &route53.GetChangeInput{
			Id: aws.String(changeID),
		}, route53SyncTimeout)
		if err != nil {
			return fmt.Errorf("Route53 change %s did not reach INSYNC: %w", changeID, err)
		}
		r53.logger.WithField("change_id", changeID).Info("Route53 change is INSYNC")
	}

	return nil
}

// listRecords retrieves resource record sets matching the given name and type
// using ListResourceRecordSets.
func (r53 *RealRoute53Manager) listRecords(ctx context.Context, name, recordType string) ([]DNSRecord, error) {
	client, err := r53.newRoute53Client(ctx)
	if err != nil {
		return nil, err
	}

	fqdn := dnsFQDN(name)

	output, err := client.ListResourceRecordSets(ctx, &route53.ListResourceRecordSetsInput{
		HostedZoneId:    aws.String(r53.zoneID),
		StartRecordName: aws.String(fqdn),
		StartRecordType: types.RRType(recordType),
		MaxItems:        aws.Int32(100),
	})
	if err != nil {
		return nil, fmt.Errorf("Route53 list request failed: %w", err)
	}

	var records []DNSRecord
	for _, rrset := range output.ResourceRecordSets {
		if aws.ToString(rrset.Name) != fqdn || string(rrset.Type) != recordType {
			continue
		}

		ttl := int(aws.ToInt64(rrset.TTL))
		for _, rr := range rrset.ResourceRecords {
			records = append(records, parseRDataValue(
				aws.ToString(rrset.Name),
				recordType,
				aws.ToString(rr.Value),
				ttl,
			))
		}
	}

	return records, nil
}
