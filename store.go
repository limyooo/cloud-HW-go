package main

import (
	"context"
	"errors"
)

// Item is a record kept in DynamoDB (one item per id) and mirrored to S3
// as a JSON object at items/<id>.json.
type Item struct {
	ID    string  `json:"id" dynamodbav:"id"`
	Name  string  `json:"name" dynamodbav:"name"`
	Price float64 `json:"price" dynamodbav:"price"`
}

var (
	// ErrNotFound is returned when no item has the given id.
	ErrNotFound = errors.New("item not found")
	// ErrAlreadyExists is returned when creating an item whose id is taken.
	ErrAlreadyExists = errors.New("item already exists")
)

// Store is the storage the HTTP handlers depend on.
type Store interface {
	List(ctx context.Context) ([]Item, error)
	Get(ctx context.Context, id string) (Item, error)
	Create(ctx context.Context, it Item) (Item, error)
	Update(ctx context.Context, id string, it Item) (Item, error)
	Delete(ctx context.Context, id string) error
}
