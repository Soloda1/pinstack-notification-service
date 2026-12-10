package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	model "pinstack-notification-service/internal/domain/models"
	notification_service "pinstack-notification-service/internal/domain/ports/input"
	ports "pinstack-notification-service/internal/domain/ports/output"
	"pinstack-notification-service/internal/infrastructure/config"

	"github.com/confluentinc/confluent-kafka-go/v2/kafka"
	"github.com/soloda1/pinstack-proto-definitions/custom_errors"
	"github.com/soloda1/pinstack-proto-definitions/events"
)

type NotificationConsumer struct {
	config              config.KafkaConfig
	log                 ports.Logger
	notificationService notification_service.NotificationService
	metrics             ports.MetricsProvider
}

func NewNotificationConsumer(cfg config.KafkaConfig, log ports.Logger, notificationSvc notification_service.NotificationService, metrics ports.MetricsProvider) *NotificationConsumer {
	return &NotificationConsumer{
		config:              cfg,
		log:                 log,
		notificationService: notificationSvc,
		metrics:             metrics,
	}
}

// Start runs until cancelled. An interrupted session resumes at the committed offset.
func (c *NotificationConsumer) Start(ctx context.Context) {
	for ctx.Err() == nil {
		err := c.consume(ctx)
		if ctx.Err() != nil {
			return
		}
		c.log.Warn("Restarting Kafka consumer session", slog.Any("error", err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func (c *NotificationConsumer) consume(ctx context.Context) error {
	consumer, err := kafka.NewConsumer(&kafka.ConfigMap{
		"bootstrap.servers":        c.config.Brokers,
		"group.id":                 c.config.ConsumerGroupID,
		"auto.offset.reset":        "earliest",
		"enable.auto.commit":       false,
		"enable.auto.offset.store": false,
		"session.timeout.ms":       c.config.SessionTimeoutMs,
		"max.poll.interval.ms":     c.config.MaxPollIntervalMs,
	})
	if err != nil {
		return err
	}
	defer func() {
		if err := consumer.Close(); err != nil {
			c.log.Warn("Failed to close Kafka consumer", slog.String("error", err.Error()))
		}
	}()

	if err := consumer.SubscribeTopics([]string{c.config.RelationTopic}, nil); err != nil {
		return err
	}

	for ctx.Err() == nil {
		msg, err := consumer.ReadMessage(250 * time.Millisecond)
		if err != nil {
			var kafkaErr kafka.Error
			if errors.As(err, &kafkaErr) && kafkaErr.Code() == kafka.ErrTimedOut {
				continue
			}
			return err
		}

		messageCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = c.processMessage(messageCtx, msg)
		cancel()
		if err != nil {
			// Invalid messages and deleted recipients cannot be recovered by retrying.
			if !errors.Is(err, errInvalidEvent) && !errors.Is(err, custom_errors.ErrUserNotFound) {
				return fmt.Errorf("process %s: %w", msg.TopicPartition, err)
			}
			c.log.Warn("Skipping Kafka event", slog.String("position", msg.TopicPartition.String()), slog.String("error", err.Error()))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := consumer.CommitMessage(msg); err != nil {
			return fmt.Errorf("commit %s: %w", msg.TopicPartition, err)
		}
	}
	return ctx.Err()
}

var errInvalidEvent = errors.New("invalid notification event")

func (c *NotificationConsumer) processMessage(ctx context.Context, msg *kafka.Message) (err error) {
	start := time.Now()
	topic := "unknown"
	if msg.TopicPartition.Topic != nil {
		topic = *msg.TopicPartition.Topic
	}
	defer func() {
		c.metrics.IncrementKafkaMessages(topic, "consume", err == nil)
		c.metrics.RecordKafkaMessageDuration(topic, "consume", time.Since(start))
	}()

	var eventType, rawEventID string
	for _, header := range msg.Headers {
		switch header.Key {
		case "event_type":
			eventType = string(header.Value)
		case "event_id":
			rawEventID = string(header.Value)
		}
	}
	if eventType != string(events.EventTypeFollowCreated) {
		return fmt.Errorf("%w: unsupported type %q", errInvalidEvent, eventType)
	}
	eventID, err := strconv.ParseInt(rawEventID, 10, 64)
	if err != nil || eventID <= 0 {
		return fmt.Errorf("%w: missing or invalid event_id", errInvalidEvent)
	}

	var followEvent events.FollowCreatedPayload
	if err := json.Unmarshal(msg.Value, &followEvent); err != nil {
		return fmt.Errorf("%w: decode follow_created: %v", errInvalidEvent, err)
	}
	if followEvent.FolloweeID <= 0 || followEvent.FollowerID <= 0 {
		return fmt.Errorf("%w: invalid subscription participants", errInvalidEvent)
	}

	_, err = c.notificationService.SaveNotification(ctx, &model.Notification{
		EventID:   &eventID,
		UserID:    followEvent.FolloweeID,
		Type:      events.EventTypeFollowCreated,
		CreatedAt: time.Now(),
		Payload:   msg.Value,
	})
	c.metrics.IncrementNotificationOperations("process_follow_event", err == nil)
	return err
}
