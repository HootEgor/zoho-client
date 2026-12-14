package repository

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
	"zohoclient/entity"
	"zohoclient/internal/config"
	"zohoclient/internal/lib/sl"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

const (
	ordersCollection      = "orders"
	paymentsCollection    = "payments"
	smartsenderCollection = "smartsender_state"
)

// versionedCollections hold one document per OpenCart order with an appended version history, so
// expiry treats them alike.
var versionedCollections = []string{ordersCollection, paymentsCollection}

type MongoDB struct {
	ctx           context.Context
	clientOptions *options.ClientOptions
	database      string
	expiredDays   int
	log           *slog.Logger
}

func NewMongoClient(conf *config.Config, logger *slog.Logger) (*MongoDB, error) {
	if !conf.Mongo.Enabled {
		return nil, nil
	}
	connectionUri := fmt.Sprintf("mongodb://%s:%s", conf.Mongo.Host, conf.Mongo.Port)
	clientOptions := options.Client().ApplyURI(connectionUri)
	if conf.Mongo.User != "" {
		clientOptions.SetAuth(options.Credential{
			Username:   conf.Mongo.User,
			Password:   conf.Mongo.Password,
			AuthSource: conf.Mongo.Database,
		})
	}
	client := &MongoDB{
		ctx:           context.Background(),
		clientOptions: clientOptions,
		database:      conf.Mongo.Database,
		expiredDays:   conf.Mongo.ExpiredDays,
		log:           logger.With(sl.Module("mongodb")),
	}
	return client, nil
}

func (m *MongoDB) connect() (*mongo.Client, error) {
	connection, err := mongo.Connect(m.ctx, m.clientOptions)
	if err != nil {
		return nil, fmt.Errorf("mongodb connect error: %w", err)
	}
	return connection, nil
}

func (m *MongoDB) disconnect(connection *mongo.Client) {
	_ = connection.Disconnect(m.ctx)
}

func (m *MongoDB) findError(err error) error {
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil
	}
	return fmt.Errorf("mongodb find error: %w", err)
}

// pingTimeout bounds a health check so an unreachable MongoDB cannot hold the /health request
// open until the router's own timeout fires.
const pingTimeout = 2 * time.Second

// Ping reports whether MongoDB is reachable. The client connects per operation, so this covers the
// dial as well as the server's response.
func (m *MongoDB) Ping() error {
	ctx, cancel := context.WithTimeout(m.ctx, pingTimeout)
	defer cancel()

	connection, err := mongo.Connect(ctx, m.clientOptions)
	if err != nil {
		return fmt.Errorf("mongodb connect error: %w", err)
	}
	defer func() { _ = connection.Disconnect(ctx) }()

	if err := connection.Ping(ctx, nil); err != nil {
		return fmt.Errorf("mongodb ping error: %w", err)
	}
	return nil
}

// SaveOrderVersion saves or updates an order with a new version in MongoDB.
// If the order exists, appends the new version. If not, creates a new order document.
// Version ID is auto-generated as sequential number (0, 1, 2, ...).
func (m *MongoDB) SaveOrderVersion(orderID int64, payload string) error {
	return m.saveVersion(ordersCollection, orderID, payload)
}

// SavePaymentUpdate appends the payload of a payments webhook to the order's payment history. It
// is kept apart from the order versions so /versions still lists what the order itself looked
// like, uninterrupted by payment traffic.
func (m *MongoDB) SavePaymentUpdate(orderID int64, payload string) error {
	return m.saveVersion(paymentsCollection, orderID, payload)
}

// saveVersion appends a payload to the order's document in the named collection, creating the
// document with version 0 when this is the first payload for that order.
func (m *MongoDB) saveVersion(collectionName string, orderID int64, payload string) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(collectionName)

	// Try to find existing order
	filter := bson.M{"order_id": orderID}
	var existingOrder entity.MongoOrder
	err = collection.FindOne(m.ctx, filter).Decode(&existingOrder)

	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			// Create new order document with version 0
			version := entity.Version{ID: "0", Payload: payload, CreationDate: time.Now()}
			newOrder := entity.MongoOrder{
				CreationDate: time.Now(),
				OrderID:      orderID,
				Versions:     []entity.Version{version},
			}
			_, err = collection.InsertOne(m.ctx, newOrder)
			if err != nil {
				return fmt.Errorf("mongodb insert error: %w", err)
			}
			return nil
		}
		return m.findError(err)
	}

	// Order exists, append new version with next sequential ID
	nextID := fmt.Sprintf("%d", len(existingOrder.Versions))
	version := entity.Version{ID: nextID, Payload: payload, CreationDate: time.Now()}
	update := bson.M{
		"$push": bson.M{"versions": version},
	}
	_, err = collection.UpdateOne(m.ctx, filter, update)
	if err != nil {
		return fmt.Errorf("mongodb update error: %w", err)
	}

	return nil
}

// DeleteExpired removes documents older than expiredDays from every versioned collection.
// Returns the number of deleted documents.
func (m *MongoDB) DeleteExpired() (int64, error) {
	if m.expiredDays <= 0 {
		return 0, nil
	}

	connection, err := m.connect()
	if err != nil {
		return 0, err
	}
	defer m.disconnect(connection)

	cutoffDate := time.Now().AddDate(0, 0, -m.expiredDays)
	filter := bson.M{"creation_date": bson.M{"$lt": cutoffDate}}

	var deleted int64
	for _, collectionName := range versionedCollections {
		collection := connection.Database(m.database).Collection(collectionName)

		result, err := collection.DeleteMany(m.ctx, filter)
		if err != nil {
			return deleted, fmt.Errorf("mongodb delete error: %w", err)
		}
		if result.DeletedCount > 0 {
			m.log.Info("deleted expired documents from mongodb",
				slog.String("collection", collectionName),
				slog.Int64("deleted_count", result.DeletedCount),
				slog.Int("expired_days", m.expiredDays))
		}
		deleted += result.DeletedCount
	}

	return deleted, nil
}

// SSState represents SmartSender state document in MongoDB
type SSState struct {
	ChatID            string    `bson:"chat_id"`
	LastProcessedTime time.Time `bson:"last_processed_time"`
}

// GetSSLastProcessedTime retrieves the last processed time for a chat from MongoDB
func (m *MongoDB) GetSSLastProcessedTime(chatID string) (time.Time, error) {
	connection, err := m.connect()
	if err != nil {
		return time.Time{}, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(smartsenderCollection)

	var state SSState
	err = collection.FindOne(m.ctx, bson.M{"chat_id": chatID}).Decode(&state)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return time.Time{}, nil
		}
		return time.Time{}, fmt.Errorf("mongodb find error: %w", err)
	}

	return state.LastProcessedTime, nil
}

// SetSSLastProcessedTime saves the last processed time for a chat to MongoDB
func (m *MongoDB) SetSSLastProcessedTime(chatID string, t time.Time) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(smartsenderCollection)

	filter := bson.M{"chat_id": chatID}
	update := bson.M{"$set": bson.M{"chat_id": chatID, "last_processed_time": t}}
	opts := options.Update().SetUpsert(true)

	_, err = collection.UpdateOne(m.ctx, filter, update, opts)
	if err != nil {
		return fmt.Errorf("mongodb upsert error: %w", err)
	}

	return nil
}

// GetAllSSLastProcessedTimes retrieves all chat last processed times from MongoDB
func (m *MongoDB) GetAllSSLastProcessedTimes() (map[string]time.Time, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(smartsenderCollection)

	cursor, err := collection.Find(m.ctx, bson.M{})
	if err != nil {
		return nil, fmt.Errorf("mongodb find error: %w", err)
	}
	defer cursor.Close(m.ctx)

	result := make(map[string]time.Time)
	for cursor.Next(m.ctx) {
		var state SSState
		if err := cursor.Decode(&state); err != nil {
			continue
		}
		result[state.ChatID] = state.LastProcessedTime
	}

	return result, nil
}

// ListOrderVersions returns the versions stored for an order in the order they were written,
// without their payloads — the list is a directory, the payload is only read for one version at a
// time by GetOrderVersion. An order that was never stored yields no versions and no error.
func (m *MongoDB) ListOrderVersions(orderID int64) ([]entity.Version, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(ordersCollection)

	opts := options.FindOne().SetProjection(bson.M{"versions.payload": 0})
	var order entity.MongoOrder
	err = collection.FindOne(m.ctx, bson.M{"order_id": orderID}, opts).Decode(&order)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, fmt.Errorf("mongodb find error: %w", err)
	}

	return order.Versions, nil
}

// GetOrderVersion returns a single stored version of an order, or nil when the order or that
// version does not exist.
func (m *MongoDB) GetOrderVersion(orderID int64, versionID string) (*entity.Version, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	collection := connection.Database(m.database).Collection(ordersCollection)

	// $elemMatch keeps the requested version alone in the result, so a long history is not
	// transferred to serve one version.
	opts := options.FindOne().SetProjection(bson.M{
		"versions": bson.M{"$elemMatch": bson.M{"id": versionID}},
	})
	var order entity.MongoOrder
	err = collection.FindOne(m.ctx, bson.M{"order_id": orderID}, opts).Decode(&order)
	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			return nil, nil
		}
		return nil, fmt.Errorf("mongodb find error: %w", err)
	}
	if len(order.Versions) == 0 {
		return nil, nil
	}

	return &order.Versions[0], nil
}

const notifyCollection = "notify_queue"

// InsertNotifyJob stores a new job keyed by its idempotency key. It reports false, with no error,
// when a job under that key already exists: a repeated webhook yields the same key.
func (m *MongoDB) InsertNotifyJob(job *entity.NotifyJob) (bool, error) {
	connection, err := m.connect()
	if err != nil {
		return false, err
	}
	defer m.disconnect(connection)

	_, err = connection.Database(m.database).Collection(notifyCollection).InsertOne(m.ctx, job)
	if mongo.IsDuplicateKeyError(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("mongodb insert error: %w", err)
	}
	return true, nil
}

// NotifyJobHandled reports whether a job for this order and mail code is pending or done, so a
// letter the shop sends once per order is not queued again under a new key.
func (m *MongoDB) NotifyJobHandled(orderID int64, mailCode string) (bool, error) {
	connection, err := m.connect()
	if err != nil {
		return false, err
	}
	defer m.disconnect(connection)

	filter := bson.M{
		"order_id":  orderID,
		"mail_code": mailCode,
		"state":     bson.M{"$in": []string{entity.NotifyPending, entity.NotifyDone}},
	}
	n, err := connection.Database(m.database).Collection(notifyCollection).CountDocuments(m.ctx, filter)
	if err != nil {
		return false, fmt.Errorf("mongodb count error: %w", err)
	}
	return n > 0, nil
}

// DueNotifyJobs returns pending jobs whose next attempt is due, oldest first.
func (m *MongoDB) DueNotifyJobs(now time.Time, limit int) ([]*entity.NotifyJob, error) {
	connection, err := m.connect()
	if err != nil {
		return nil, err
	}
	defer m.disconnect(connection)

	filter := bson.M{"state": entity.NotifyPending, "next_at": bson.M{"$lte": now}}
	opts := options.Find().SetSort(bson.D{{Key: "created_at", Value: 1}}).SetLimit(int64(limit))
	cursor, err := connection.Database(m.database).Collection(notifyCollection).Find(m.ctx, filter, opts)
	if err != nil {
		return nil, fmt.Errorf("mongodb find error: %w", err)
	}
	defer func() { _ = cursor.Close(m.ctx) }()

	var jobs []*entity.NotifyJob
	if err := cursor.All(m.ctx, &jobs); err != nil {
		return nil, fmt.Errorf("mongodb decode error: %w", err)
	}
	return jobs, nil
}

// SaveNotifyJob stores the worker's view of the job. latest_status is left out: it belongs to the
// webhook side and may have changed while the call was in flight. Only a job still pending is
// written: one given up meanwhile (DropPendingCertificateJobs) stays given up.
func (m *MongoDB) SaveNotifyJob(job *entity.NotifyJob) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	set := bson.M{
		"state": job.State, "attempts": job.Attempts, "next_at": job.NextAt, "updated_at": job.UpdatedAt,
		"last_http": job.LastHTTP, "last_status": job.LastStatus, "last_error": job.LastError,
		"log_id": job.LogID, "status_written": job.StatusWritten,
	}
	_, err = connection.Database(m.database).Collection(notifyCollection).
		UpdateOne(m.ctx, bson.M{"_id": job.Key, "state": entity.NotifyPending}, bson.M{"$set": set})
	if err != nil {
		return fmt.Errorf("mongodb update error: %w", err)
	}
	return nil
}

// SupersedeNotifyJobs records on the order's pending jobs the status a later webhook resolved.
func (m *MongoDB) SupersedeNotifyJobs(orderID int64, status int) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	_, err = connection.Database(m.database).Collection(notifyCollection).UpdateMany(m.ctx,
		bson.M{"order_id": orderID, "state": entity.NotifyPending},
		bson.M{"$set": bson.M{"latest_status": status}})
	if err != nil {
		return fmt.Errorf("mongodb update error: %w", err)
	}
	return nil
}

// NotifyJobLatestStatus re-reads latest_status of one job.
func (m *MongoDB) NotifyJobLatestStatus(key string) (int, error) {
	connection, err := m.connect()
	if err != nil {
		return 0, err
	}
	defer m.disconnect(connection)

	var doc struct {
		LatestStatus int `bson:"latest_status"`
	}
	err = connection.Database(m.database).Collection(notifyCollection).
		FindOne(m.ctx, bson.M{"_id": key}).Decode(&doc)
	if err != nil {
		return 0, fmt.Errorf("mongodb find error: %w", err)
	}
	return doc.LatestStatus, nil
}

// DropPendingCertificateJobs gives up a certificate's jobs still waiting other than keep: a newer
// status from Zoho replaces them, and a retried older one must not land after it.
func (m *MongoDB) DropPendingCertificateJobs(certificateID int64, keep string) error {
	connection, err := m.connect()
	if err != nil {
		return err
	}
	defer m.disconnect(connection)

	_, err = connection.Database(m.database).Collection(notifyCollection).UpdateMany(m.ctx,
		bson.M{"kind": entity.NotifyKindCertificate, "certificate_id": certificateID, "state": entity.NotifyPending,
			"_id": bson.M{"$ne": keep}},
		bson.M{"$set": bson.M{"state": entity.NotifyFailed, "last_error": "superseded by a newer status", "updated_at": time.Now()}})
	if err != nil {
		return fmt.Errorf("mongodb update error: %w", err)
	}
	return nil
}
