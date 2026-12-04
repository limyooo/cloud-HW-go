package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// AWSStore keeps every item in a DynamoDB table and a matching JSON object in
// an S3 bucket. The endpoint comes from AWS_ENDPOINT_URL (LocalStack locally).
type AWSStore struct {
	db     *dynamodb.Client
	s3     *s3.Client
	table  string
	bucket string
}

func NewAWSStore(ctx context.Context, table, bucket string) (*AWSStore, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	return &AWSStore{
		db: dynamodb.NewFromConfig(cfg),
		// Path-style URLs (http://localstack:4566/bucket/key) are needed for LocalStack.
		s3:     s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true }),
		table:  table,
		bucket: bucket,
	}, nil
}

func objectKey(id string) string { return fmt.Sprintf("items/%s.json", id) }

func itemKey(id string) map[string]ddbtypes.AttributeValue {
	return map[string]ddbtypes.AttributeValue{"id": &ddbtypes.AttributeValueMemberS{Value: id}}
}

var idName = map[string]string{"#id": "id"}

// EnsureResources creates the table and bucket if they do not exist yet.
func (s *AWSStore) EnsureResources(ctx context.Context) error {
	_, err := s.db.DescribeTable(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(s.table)})
	var notFound *ddbtypes.ResourceNotFoundException
	switch {
	case errors.As(err, &notFound):
		_, err = s.db.CreateTable(ctx, &dynamodb.CreateTableInput{
			TableName: aws.String(s.table),
			AttributeDefinitions: []ddbtypes.AttributeDefinition{
				{AttributeName: aws.String("id"), AttributeType: ddbtypes.ScalarAttributeTypeS},
			},
			KeySchema: []ddbtypes.KeySchemaElement{
				{AttributeName: aws.String("id"), KeyType: ddbtypes.KeyTypeHash},
			},
			BillingMode: ddbtypes.BillingModePayPerRequest,
		})
		var inUse *ddbtypes.ResourceInUseException
		if err != nil && !errors.As(err, &inUse) {
			return fmt.Errorf("create table: %w", err)
		}
		waiter := dynamodb.NewTableExistsWaiter(s.db)
		if err := waiter.Wait(ctx, &dynamodb.DescribeTableInput{TableName: aws.String(s.table)}, 30*time.Second); err != nil {
			return fmt.Errorf("wait for table: %w", err)
		}
	case err != nil:
		return fmt.Errorf("describe table: %w", err)
	}

	if _, err := s.s3.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)}); err != nil {
		_, err = s.s3.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(s.bucket)})
		var owned *s3types.BucketAlreadyOwnedByYou
		if err != nil && !errors.As(err, &owned) {
			return fmt.Errorf("create bucket: %w", err)
		}
	}
	return nil
}

func (s *AWSStore) List(ctx context.Context) ([]Item, error) {
	items := []Item{}
	pages := dynamodb.NewScanPaginator(s.db, &dynamodb.ScanInput{TableName: aws.String(s.table)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		var batch []Item
		if err := attributevalue.UnmarshalListOfMaps(page.Items, &batch); err != nil {
			return nil, fmt.Errorf("unmarshal items: %w", err)
		}
		items = append(items, batch...)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, nil
}

func (s *AWSStore) Get(ctx context.Context, id string) (Item, error) {
	out, err := s.db.GetItem(ctx, &dynamodb.GetItemInput{
		TableName:      aws.String(s.table),
		Key:            itemKey(id),
		ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		return Item{}, fmt.Errorf("get item: %w", err)
	}
	if out.Item == nil {
		return Item{}, ErrNotFound
	}
	var it Item
	if err := attributevalue.UnmarshalMap(out.Item, &it); err != nil {
		return Item{}, fmt.Errorf("unmarshal item: %w", err)
	}
	return it, nil
}

func (s *AWSStore) Create(ctx context.Context, it Item) (Item, error) {
	if err := s.putItem(ctx, it, "attribute_not_exists(#id)"); err != nil {
		if isConditionFailed(err) {
			return Item{}, ErrAlreadyExists
		}
		return Item{}, err
	}
	if err := s.putObject(ctx, it); err != nil {
		// Roll back so DynamoDB and S3 never disagree.
		_, _ = s.db.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(s.table), Key: itemKey(it.ID)})
		return Item{}, err
	}
	return it, nil
}

func (s *AWSStore) Update(ctx context.Context, id string, it Item) (Item, error) {
	it.ID = id
	if err := s.putItem(ctx, it, "attribute_exists(#id)"); err != nil {
		if isConditionFailed(err) {
			return Item{}, ErrNotFound
		}
		return Item{}, err
	}
	if err := s.putObject(ctx, it); err != nil {
		return Item{}, err
	}
	return it, nil
}

func (s *AWSStore) Delete(ctx context.Context, id string) error {
	_, err := s.db.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName:                aws.String(s.table),
		Key:                      itemKey(id),
		ConditionExpression:      aws.String("attribute_exists(#id)"),
		ExpressionAttributeNames: idName,
	})
	if isConditionFailed(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("delete item: %w", err)
	}
	if _, err := s.s3.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(s.bucket),
		Key:    aws.String(objectKey(id)),
	}); err != nil {
		return fmt.Errorf("delete object: %w", err)
	}
	return nil
}

// putItem writes the item to DynamoDB only if the condition holds.
func (s *AWSStore) putItem(ctx context.Context, it Item, condition string) error {
	av, err := attributevalue.MarshalMap(it)
	if err != nil {
		return fmt.Errorf("marshal item: %w", err)
	}
	_, err = s.db.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:                aws.String(s.table),
		Item:                     av,
		ConditionExpression:      aws.String(condition),
		ExpressionAttributeNames: idName,
	})
	return err
}

// putObject writes the item as JSON to S3 at items/<id>.json.
func (s *AWSStore) putObject(ctx context.Context, it Item) error {
	body, err := json.Marshal(it)
	if err != nil {
		return fmt.Errorf("marshal object: %w", err)
	}
	_, err = s.s3.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.bucket),
		Key:         aws.String(objectKey(it.ID)),
		Body:        bytes.NewReader(body),
		ContentType: aws.String("application/json"),
	})
	if err != nil {
		return fmt.Errorf("put object: %w", err)
	}
	return nil
}

func isConditionFailed(err error) bool {
	var ccf *ddbtypes.ConditionalCheckFailedException
	return errors.As(err, &ccf)
}
