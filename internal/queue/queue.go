// Package queue moves jobs through RabbitMQ.
package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/afa000/flakefleet/internal/store"
)

type Queue struct {
	conn *amqp.Connection
	ch   *amqp.Channel
	name string
}

// Open connects and makes sure the queue exists. The queue is durable, so it
// survives a RabbitMQ restart.
//
// It is a classic queue on purpose. RabbitMQ 4.4 quorum queues drop a message
// after 20 failed deliveries and take it back if a run lasts over 30 minutes.
func Open(url, name string) (*Queue, error) {
	conn, err := amqp.Dial(url)
	if err != nil {
		return nil, fmt.Errorf("connect to RabbitMQ: %w", err)
	}
	q := &Queue{conn: conn, name: name}
	if q.ch, err = conn.Channel(); err == nil {
		_, err = q.ch.QueueDeclare(name, true, false, false, false, amqp.Table{"x-queue-type": "classic"})
	}
	if err == nil {
		err = q.ch.Confirm(false) // ask RabbitMQ to confirm each published message
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("set up queue %q: %w", name, err)
	}
	return q, nil
}

// Close disconnects. RabbitMQ gives any unacknowledged job to another worker.
func (q *Queue) Close() { q.conn.Close() }

// Publish sends jobs and returns nil only once RabbitMQ has confirmed them all.
func (q *Queue) Publish(ctx context.Context, jobs []store.Job) error {
	confirms := make([]*amqp.DeferredConfirmation, len(jobs))
	for i, job := range jobs {
		body, err := json.Marshal(job)
		if err != nil {
			return err
		}
		confirms[i], err = q.ch.PublishWithDeferredConfirmWithContext(ctx, "", q.name, false, false, amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			Body:         body,
		})
		if err != nil {
			return err
		}
	}
	for _, confirm := range confirms {
		if ok, err := confirm.WaitContext(ctx); err != nil {
			return err
		} else if !ok {
			return errors.New("RabbitMQ did not accept a job")
		}
	}
	return nil
}

// Status returns how many jobs wait in the queue and how many workers listen to it.
func (q *Queue) Status() (waiting, workers int, err error) {
	info, err := q.ch.QueueDeclarePassive(q.name, true, false, false, false, nil)
	return info.Messages, info.Consumers, err
}

// Consume passes jobs to handle one at a time until ctx ends, the connection
// drops or handle fails. A job is acknowledged only after handle returns nil.
func (q *Queue) Consume(ctx context.Context, handle func(context.Context, store.Job) error) error {
	// Hold one job at a time, so waiting jobs stay available to idle workers.
	if err := q.ch.Qos(1, 0, false); err != nil {
		return err
	}
	deliveries, err := q.ch.ConsumeWithContext(ctx, q.name, "", false, false, false, false, nil)
	if err != nil {
		return err
	}
	for d := range deliveries {
		var job store.Job
		if err := json.Unmarshal(d.Body, &job); err != nil {
			// It can never succeed, so drop it instead of receiving it forever.
			// It is not ours either: Publish only sends valid jobs.
			slog.Error("dropping a message that is not a job", "error", err)
			if err := d.Reject(false); err != nil {
				return err
			}
			continue
		}
		if err := handle(ctx, job); err != nil {
			return err
		}
		if err := d.Ack(false); err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return errors.New("lost the connection to RabbitMQ")
}
