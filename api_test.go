package main

// Integration tests: they send real HTTP requests to the API container and then
// read DynamoDB and S3 (LocalStack) directly to check that the database item and
// the S3 object match. Run them with ./run-tests.sh.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

var (
	apiURL      string
	tableName   string
	bucketName  string
	ddbClient   *dynamodb.Client
	s3Client    *s3.Client
	idCounter   atomic.Int64
	runPrefix   = fmt.Sprintf("t%d", time.Now().UnixNano())
	httpClient  = &http.Client{Timeout: 10 * time.Second}
)

func TestMain(m *testing.M) {
	apiURL = strings.TrimRight(os.Getenv("API_URL"), "/")
	if apiURL == "" {
		fmt.Println("API_URL is not set. These are integration tests: run them with ./run-tests.sh")
		os.Exit(1)
	}
	tableName = getenv("TABLE_NAME", "items")
	bucketName = getenv("BUCKET_NAME", "items-bucket")

	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		fmt.Println("load AWS config:", err)
		os.Exit(1)
	}
	ddbClient = dynamodb.NewFromConfig(cfg)
	s3Client = s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })

	deadline := time.Now().Add(2 * time.Minute)
	for {
		resp, err := httpClient.Get(apiURL + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			fmt.Println("API never became healthy at", apiURL)
			os.Exit(1)
		}
		time.Sleep(time.Second)
	}
	os.Exit(m.Run())
}

// ---- helpers ----

// newID returns a unique id and removes its DynamoDB item and S3 object after the test.
func newID(t *testing.T) string {
	t.Helper()
	id := fmt.Sprintf("%s-%d", runPrefix, idCounter.Add(1))
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = ddbClient.DeleteItem(ctx, &dynamodb.DeleteItemInput{TableName: aws.String(tableName), Key: itemKey(id)})
		_, _ = s3Client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(bucketName), Key: aws.String(objectKey(id))})
	})
	return id
}

// send makes a request; a non-empty body is sent as JSON.
func send(t *testing.T, method, path, body string) (int, []byte) {
	t.Helper()
	return sendWithType(t, method, path, body, "application/json")
}

func sendWithType(t *testing.T, method, path, body, contentType string) (int, []byte) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, apiURL+path, r)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if body != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func fromJSON[T any](t *testing.T, data []byte) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("response is not valid JSON (%q): %v", data, err)
	}
	return v
}

func assertStatus(t *testing.T, got, want int, body []byte) {
	t.Helper()
	if got != want {
		t.Fatalf("status = %d, want %d (body: %s)", got, want, body)
	}
}

func assertErrorBody(t *testing.T, body []byte) {
	t.Helper()
	if msg := fromJSON[map[string]string](t, body)["error"]; msg == "" {
		t.Fatalf("expected a JSON error message, got %s", body)
	}
}

// dbItem reads the item straight from DynamoDB.
func dbItem(t *testing.T, id string) (Item, bool) {
	t.Helper()
	out, err := ddbClient.GetItem(context.Background(), &dynamodb.GetItemInput{
		TableName: aws.String(tableName), Key: itemKey(id), ConsistentRead: aws.Bool(true),
	})
	if err != nil {
		t.Fatalf("DynamoDB GetItem: %v", err)
	}
	if out.Item == nil {
		return Item{}, false
	}
	var it Item
	if err := attributevalue.UnmarshalMap(out.Item, &it); err != nil {
		t.Fatalf("unmarshal DynamoDB item: %v", err)
	}
	return it, true
}

// s3Item reads the object straight from S3.
func s3Item(t *testing.T, id string) (Item, bool) {
	t.Helper()
	out, err := s3Client.GetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(bucketName), Key: aws.String(objectKey(id)),
	})
	var noKey *s3types.NoSuchKey
	if errors.As(err, &noKey) {
		return Item{}, false
	}
	if err != nil {
		t.Fatalf("S3 GetObject: %v", err)
	}
	defer out.Body.Close()
	data, _ := io.ReadAll(out.Body)
	return fromJSON[Item](t, data), true
}

// assertStored checks that DynamoDB and S3 both hold want, so they match each other.
func assertStored(t *testing.T, want Item) {
	t.Helper()
	db, inDB := dbItem(t, want.ID)
	obj, inS3 := s3Item(t, want.ID)
	if !inDB || !inS3 {
		t.Fatalf("item %q: in DynamoDB=%v, in S3=%v; want both", want.ID, inDB, inS3)
	}
	if db != want {
		t.Errorf("DynamoDB item = %+v, want %+v", db, want)
	}
	if obj != want {
		t.Errorf("S3 object = %+v, want %+v", obj, want)
	}
	if db != obj {
		t.Errorf("DynamoDB item %+v does not match S3 object %+v", db, obj)
	}
}

// assertAbsent checks that neither DynamoDB nor S3 has the item.
func assertAbsent(t *testing.T, id string) {
	t.Helper()
	_, inDB := dbItem(t, id)
	_, inS3 := s3Item(t, id)
	if inDB || inS3 {
		t.Fatalf("item %q: in DynamoDB=%v, in S3=%v; want neither", id, inDB, inS3)
	}
}

// create adds an item through the API and checks it was created.
func create(t *testing.T, it Item) {
	t.Helper()
	status, body := send(t, http.MethodPost, "/items", toJSON(t, it))
	assertStatus(t, status, http.StatusCreated, body)
}

// ---- GET ----

func TestGetWithIDReturnsItemFromDatabase(t *testing.T) {
	want := Item{ID: newID(t), Name: "pen", Price: 1.5}
	create(t, want)

	status, body := send(t, http.MethodGet, "/items?id="+want.ID, "")

	assertStatus(t, status, http.StatusOK, body)
	if got := fromJSON[Item](t, body); got != want {
		t.Fatalf("GET returned %+v, want %+v", got, want)
	}
	assertStored(t, want)
}

func TestGetWithUnknownIDReturnsNotFound(t *testing.T) {
	id := newID(t)

	status, body := send(t, http.MethodGet, "/items?id="+id, "")

	assertStatus(t, status, http.StatusNotFound, body)
	assertErrorBody(t, body)
	assertAbsent(t, id)
}

func TestGetWithNoParametersListsAllItems(t *testing.T) {
	a := Item{ID: newID(t), Name: "apple", Price: 1}
	b := Item{ID: newID(t), Name: "banana", Price: 0.25}
	create(t, a)
	create(t, b)

	status, body := send(t, http.MethodGet, "/items", "")

	assertStatus(t, status, http.StatusOK, body)
	found := map[string]Item{}
	for _, it := range fromJSON[[]Item](t, body) {
		found[it.ID] = it
	}
	for _, want := range []Item{a, b} {
		if found[want.ID] != want {
			t.Errorf("list is missing %+v", want)
		}
		assertStored(t, want)
	}
}

func TestGetWithIncorrectParametersReturnsBadRequest(t *testing.T) {
	cases := map[string]string{
		"unknown parameter":     "/items?name=pen",
		"empty id":              "/items?id=",
		"invalid id characters": "/items?id=bad%20id!",
		"id given twice":        "/items?id=a&id=b",
		"extra parameter":       "/items?id=a&color=red",
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			status, body := send(t, http.MethodGet, path, "")
			assertStatus(t, status, http.StatusBadRequest, body)
			assertErrorBody(t, body)
		})
	}
}

// ---- POST ----

func TestPostStoresItemInDatabaseAndS3(t *testing.T) {
	want := Item{ID: newID(t), Name: "notebook", Price: 3.75}

	status, body := send(t, http.MethodPost, "/items", toJSON(t, want))

	assertStatus(t, status, http.StatusCreated, body)
	if got := fromJSON[Item](t, body); got != want {
		t.Fatalf("POST returned %+v, want %+v", got, want)
	}
	assertStored(t, want)
}

func TestDuplicatePostReturnsConflict(t *testing.T) {
	original := Item{ID: newID(t), Name: "original", Price: 1}
	create(t, original)

	duplicate := Item{ID: original.ID, Name: "impostor", Price: 99}
	status, body := send(t, http.MethodPost, "/items", toJSON(t, duplicate))

	assertStatus(t, status, http.StatusConflict, body)
	assertErrorBody(t, body)
	assertStored(t, original) // the original is unchanged in both places
}

func TestPostWithNonJSONBodyIsRejected(t *testing.T) {
	id := newID(t)

	status, body := sendWithType(t, http.MethodPost, "/items", "id="+id+"&name=pen", "application/x-www-form-urlencoded")

	assertStatus(t, status, http.StatusUnsupportedMediaType, body)
	assertAbsent(t, id)
}

func TestPostWithInvalidJSONIsRejected(t *testing.T) {
	id := newID(t)

	status, body := send(t, http.MethodPost, "/items", `{"id":"`+id+`","price":2}`) // missing name

	assertStatus(t, status, http.StatusBadRequest, body)
	assertErrorBody(t, body)
	assertAbsent(t, id)
}

// ---- PUT ----

func TestPutUpdatesItemInDatabaseAndS3(t *testing.T) {
	id := newID(t)
	create(t, Item{ID: id, Name: "pencil", Price: 0.5})

	want := Item{ID: id, Name: "mechanical pencil", Price: 2.25}
	status, body := send(t, http.MethodPut, "/items/"+id, `{"name":"mechanical pencil","price":2.25}`)

	assertStatus(t, status, http.StatusOK, body)
	if got := fromJSON[Item](t, body); got != want {
		t.Fatalf("PUT returned %+v, want %+v", got, want)
	}
	assertStored(t, want)
}

func TestPutWithNoValidTargetReturnsNotFound(t *testing.T) {
	id := newID(t)

	status, body := send(t, http.MethodPut, "/items/"+id, `{"name":"ghost","price":1}`)

	assertStatus(t, status, http.StatusNotFound, body)
	assertErrorBody(t, body)
	assertAbsent(t, id) // PUT must not create the item
}

// ---- DELETE ----

func TestDeleteRemovesItemFromDatabaseAndS3(t *testing.T) {
	it := Item{ID: newID(t), Name: "eraser", Price: 0.75}
	create(t, it)
	assertStored(t, it)

	status, body := send(t, http.MethodDelete, "/items/"+it.ID, "")

	assertStatus(t, status, http.StatusNoContent, body)
	assertAbsent(t, it.ID)
}

func TestDeleteWithNoValidTargetReturnsNotFound(t *testing.T) {
	id := newID(t)

	status, body := send(t, http.MethodDelete, "/items/"+id, "")

	assertStatus(t, status, http.StatusNotFound, body)
	assertErrorBody(t, body)
	assertAbsent(t, id)
}
