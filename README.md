# cloud-HW-go

![CI](https://github.com/limyooo/cloud-HW-go/actions/workflows/ci.yml/badge.svg)

A REST API written in Go that stores every item in a **DynamoDB table** and keeps a
matching JSON copy of it as an object in an **S3 bucket**. AWS is mocked locally with
**LocalStack**, the services are orchestrated with **Docker Compose**, and a GitHub
Actions workflow runs the tests and posts their output to **Slack**.

## Project structure

```
.
├── .github/workflows/ci.yml   # CI: runs run-tests.sh on push, PR, and manually
├── docker-compose.yml         # stack that runs until stopped: LocalStack + API
├── docker-compose.test.yml    # stack + test container; exits when the tests finish
├── run-api.sh                 # starts docker-compose.yml (Ctrl+C to stop)
├── run-tests.sh               # runs docker-compose.test.yml, posts output to Slack,
│                              #   exits 0 if tests pass, non-zero if they fail
├── Dockerfile.api             # image for the API
├── Dockerfile.test            # image that runs the integration tests
├── main.go                    # starts the server, creates the table and bucket
├── handlers.go                # HTTP routes and handlers
├── store.go                   # Item type and Store interface
├── aws_store.go               # Store implementation: DynamoDB + S3 (AWS SDK for Go v2)
├── api_test.go                # integration tests (HTTP + direct DynamoDB/S3 checks)
├── go.mod / go.sum            # dependency management
└── .env.example               # template for local secrets
```

## API

Items look like `{"id": "pen-1", "name": "pen", "price": 1.5}`. The `id` is chosen by
the client (1-64 letters, digits, `-` or `_`). Each item is stored in DynamoDB table
`items` (partition key `id`) and in S3 bucket `items-bucket` at `items/<id>.json`.
POST and PUT accept JSON only (`Content-Type: application/json`).

| Method | Path               | Success           | Errors |
|--------|--------------------|-------------------|--------|
| GET    | `/items?id=<id>`   | `200` item        | `400` missing/unknown/invalid parameter, `404` not found |
| GET    | `/items`           | `200` all items   | |
| GET    | `/items/<id>`      | `200` item        | `400` invalid id, `404` not found |
| POST   | `/items`           | `201` created     | `400` invalid body, `409` id already exists, `415` not JSON |
| PUT    | `/items/<id>`      | `200` updated     | `400` invalid id/body, `404` no such item, `415` not JSON |
| DELETE | `/items/<id>`      | `204` no content  | `400` invalid id, `404` no such item |
| GET    | `/health`          | `200`             | |

A body needs a non-empty `name` and a `price` of 0 or more; unknown fields are
rejected. Errors are JSON: `{"error": "..."}`. A write updates DynamoDB and S3
together, so the database item and the S3 object always match.

## Prerequisites

- [Docker Desktop](https://www.docker.com/products/docker-desktop/) (running)
- Git
- A **LocalStack auth token**: since March 2026 the LocalStack image needs one. Create a
  free Hobby account at <https://app.localstack.cloud> and copy the token from
  *Settings → Auth Tokens*. (Alternatively set `LOCALSTACK_IMAGE=localstack/localstack:4.14`,
  the last version that runs without a token.)
- A **Slack incoming webhook** for test output: create an app at
  <https://api.slack.com/apps>, enable **Incoming Webhooks**, and add a webhook for
  the channel.

Put both values in a local `.env` file (it is git-ignored):

```bash
cp .env.example .env
# then edit .env: LOCALSTACK_AUTH_TOKEN=... and SLACK_WEBHOOK_URL=...
```

## Running the stack

```bash
./run-api.sh
```

This builds the API and starts LocalStack and the API with `docker-compose.yml`. On
startup the API creates the DynamoDB table and S3 bucket. The API is at
<http://localhost:8080> and keeps running until you press **Ctrl+C**, which stops and
removes the containers. Use `PORT=9090 ./run-api.sh` for a different host port.

Try it from a second terminal:

```bash
curl -i -X POST localhost:8080/items -H 'Content-Type: application/json' \
     -d '{"id":"pen-1","name":"pen","price":1.5}'                          # 201
curl -i "localhost:8080/items?id=pen-1"                                    # 200
curl -i -X PUT localhost:8080/items/pen-1 -H 'Content-Type: application/json' \
     -d '{"name":"blue pen","price":2}'                                     # 200
curl -i -X DELETE localhost:8080/items/pen-1                               # 204
```

To look inside LocalStack (needs the AWS CLI):

```bash
aws --endpoint-url http://localhost:4566 dynamodb scan --table-name items
aws --endpoint-url http://localhost:4566 s3 ls s3://items-bucket/items/
```

## Running the tests

```bash
./run-tests.sh
echo $?   # 0 = all tests passed, non-zero = a test failed
```

`run-tests.sh` starts `docker-compose.test.yml` (LocalStack, the API, and a test
container), prints the test output, posts it to Slack if `SLACK_WEBHOOK_URL` is set,
removes the containers, and exits with the test container's exit code.

The tests in `api_test.go` send real HTTP requests to the API, then read DynamoDB and
S3 **directly** with the AWS SDK. Every test checks that the database item and the S3
object match (or that neither exists):

| Test | Case |
|------|------|
| `TestGetWithIDReturnsItemFromDatabase` | GET with `?id=` returns the item's JSON from the database |
| `TestGetWithUnknownIDReturnsNotFound` | GET that finds no results returns `404` |
| `TestGetWithNoParametersListsAllItems` | GET with no parameters returns `200` and all items |
| `TestGetWithIncorrectParametersReturnsBadRequest` | GET with unknown, empty, invalid, repeated or extra parameters returns `400` |
| `TestPostStoresItemInDatabaseAndS3` | POST stores the JSON body as a DynamoDB item and an S3 object |
| `TestDuplicatePostReturnsConflict` | duplicate POST returns `409` and leaves the original unchanged |
| `TestPostWithNonJSONBodyIsRejected` | a non-JSON body returns `415` and stores nothing |
| `TestPostWithInvalidJSONIsRejected` | a body without `name` returns `400` and stores nothing |
| `TestPutUpdatesItemInDatabaseAndS3` | PUT updates both the DynamoDB item and the S3 object |
| `TestPutWithNoValidTargetReturnsNotFound` | PUT to a missing id returns `404` and creates nothing |
| `TestDeleteRemovesItemFromDatabaseAndS3` | DELETE removes both the DynamoDB item and the S3 object |
| `TestDeleteWithNoValidTargetReturnsNotFound` | DELETE of a missing id returns `404` |

## Continuous integration

`.github/workflows/ci.yml` runs `./run-tests.sh` on every `push` and `pull_request`,
and manually from **Actions → CI → Run workflow** (`workflow_dispatch`). The job fails
when the tests fail, writes a summary to the run page, and the script posts the test
output to Slack with a link to the run.

Add these repository secrets in **Settings → Secrets and variables → Actions**:

| Secret | Value |
|--------|-------|
| `LOCALSTACK_AUTH_TOKEN` | your LocalStack auth token |
| `SLACK_WEBHOOK_URL` | your Slack incoming webhook URL |

## Troubleshooting

- **LocalStack exits or asks for a license/token**: `LOCALSTACK_AUTH_TOKEN` is missing
  or wrong (check `.env`, or the GitHub secret in CI).
- **Port already in use**: stop the other program or use `PORT=9090 ./run-api.sh`.
- **`permission denied: ./run-tests.sh`**: run `chmod +x run-api.sh run-tests.sh`.
