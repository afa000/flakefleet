// Package testenv gives integration tests their own database and queue name.
//
// These tests need the services in compose.yaml. They are skipped unless
// FLAKEFLEET_INTEGRATION is set, so "go test ./..." works without Docker.
package testenv

import (
	"cmp"
	"context"
	"crypto/rand"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/afa000/flakefleet/internal/store"
)

func require(t *testing.T) {
	t.Helper()
	if os.Getenv("FLAKEFLEET_INTEGRATION") == "" {
		t.Skip("set FLAKEFLEET_INTEGRATION=1 and run: docker compose up -d --wait")
	}
}

// AMQP returns the RabbitMQ address and an unused queue name. The queue is
// deleted after the test.
func AMQP(t *testing.T) (address, queue string) {
	require(t)
	address = cmp.Or(os.Getenv("FLAKEFLEET_AMQP_URL"), "amqp://flakefleet:flakefleet@127.0.0.1:5673/")
	queue = "test." + rand.Text()
	t.Cleanup(func() {
		conn, err := amqp.Dial(address)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		ch, err := conn.Channel()
		if err == nil {
			_, err = ch.QueueDelete(queue, false, false, false)
		}
		if err != nil {
			t.Error(err)
		}
	})
	return address, queue
}

// Store creates an empty database, removed after the test, and returns it with
// its address.
func Store(t *testing.T) (*store.Store, string) {
	require(t)
	ctx := context.Background()
	base := cmp.Or(os.Getenv("FLAKEFLEET_DATABASE_URL"), "postgres://flakefleet:flakefleet@127.0.0.1:5433/flakefleet")
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	name := "test_" + strings.ToLower(rand.Text())
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	address, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/" + name
	db, err := store.Open(ctx, address.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		if _, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
		admin.Close(ctx)
	})
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return db, address.String()
}
