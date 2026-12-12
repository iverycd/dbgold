package datamigrate

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"dbgold/datamigrate/failure"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// Empty identity means that the namespace was absent. Never treat a view,
// missing UUID or an inaccessible catalog as an empty collection.
type mongoCollection struct {
	id        string
	validator bool
	required  []string
}

// Only a non-sparse, unconditional unique index with every key missing
// implies a conflict without examining individual source values.
type mongoUniqueIndex struct {
	Name    string   `bson:"name"`
	Key     bson.D   `bson:"key"`
	Sparse  bool     `bson:"sparse"`
	Unique  bool     `bson:"unique"`
	Partial bson.Raw `bson:"partialFilterExpression"`
}

type mongoTarget interface {
	inspect(context.Context, string) (mongoCollection, error)
	uniqueIndexes(context.Context, string) ([]mongoUniqueIndex, error)
	count(context.Context, string) (int64, error)
	create(context.Context, string) error
	insert(context.Context, string, []bson.Raw) (int64, error)
	rename(context.Context, string, string, bool) error
	drop(context.Context, string) error
}

type mongoDatabase struct{ db *mongo.Database }

func validateMongoName(database, name string) error {
	if name == "" || !utf8.ValidString(name) || strings.ContainsAny(name, "$\x00") || strings.HasPrefix(name, "system.") || strings.Contains(name, ".system.") || len(database)+1+len(name) > 255 {
		return fmt.Errorf("无法使用原表名作为 MongoDB 集合名 %q", name)
	}
	return nil
}

func (d mongoDatabase) inspect(ctx context.Context, name string) (mongoCollection, error) {
	specs, err := d.db.ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: name}})
	if err != nil {
		return mongoCollection{}, err
	}
	if len(specs) == 0 {
		return mongoCollection{}, nil
	}
	s := specs[0]
	capped, _ := s.Options.Lookup("capped").BooleanOK()
	if len(specs) != 1 || s.Name != name || s.Type != "collection" || s.ReadOnly || s.UUID == nil || len(s.UUID.Data) != 16 ||
		s.Options.Lookup("timeseries").Type != 0 || capped || s.Options.Lookup("encryptedFields").Type != 0 {
		return mongoCollection{}, fmt.Errorf("目标 %s 不是可确认身份的普通可写集合", name)
	}
	result := mongoCollection{id: hex.EncodeToString(s.UUID.Data)}
	v, _ := s.Options.Lookup("validator").DocumentOK()
	level, _ := s.Options.Lookup("validationLevel").StringValueOK()
	action, _ := s.Options.Lookup("validationAction").StringValueOK()
	if len(v) > 5 && level != "off" {
		result.validator = true
		if req := v.Lookup("$jsonSchema", "required"); action != "warn" && req.Type == bson.TypeArray {
			if err := req.Unmarshal(&result.required); err != nil {
				return mongoCollection{}, fmt.Errorf("读取目标集合必填字段: %w", err)
			}
		}
	}
	return result, nil
}

func (d mongoDatabase) uniqueIndexes(ctx context.Context, name string) ([]mongoUniqueIndex, error) {
	cur, err := d.db.Collection(name).Indexes().List(ctx)
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var indexes []mongoUniqueIndex
	for cur.Next(ctx) {
		var idx mongoUniqueIndex
		if err := cur.Decode(&idx); err != nil {
			return nil, err
		}
		if idx.Name != "_id_" && idx.Unique {
			indexes = append(indexes, idx)
		}
	}
	return indexes, cur.Err()
}

func (d mongoDatabase) count(ctx context.Context, name string) (int64, error) {
	return d.db.Collection(name).CountDocuments(ctx, bson.D{})
}
func (d mongoDatabase) create(ctx context.Context, name string) error {
	return failure.TargetDriver(d.db.CreateCollection(ctx, name))
}
func (d mongoDatabase) insert(ctx context.Context, name string, docs []bson.Raw) (int64, error) {
	res, err := d.db.Collection(name).InsertMany(ctx, docs, options.InsertMany().SetOrdered(true))
	// The driver can return generated ids even if the write concern was not met.
	// Only count acknowledged inserts, including a successful ordered prefix.
	var bulk mongo.BulkWriteException
	if err != nil && (!errors.As(err, &bulk) || bulk.WriteConcernError != nil) {
		return 0, failure.TargetDriver(err)
	}
	if res == nil || !res.Acknowledged {
		if err != nil {
			return 0, failure.TargetDriver(err)
		}
		return 0, errors.New("MongoDB 未确认写入")
	}
	return int64(len(res.InsertedIDs)), failure.TargetDriver(err)
}
func (d mongoDatabase) rename(ctx context.Context, from, to string, replace bool) error {
	prefix := d.db.Name() + "."
	cmd := bson.D{{Key: "renameCollection", Value: prefix + from}, {Key: "to", Value: prefix + to}, {Key: "dropTarget", Value: replace},
		{Key: "writeConcern", Value: bson.D{{Key: "w", Value: "majority"}}}}
	return failure.TargetDriver(d.db.Client().Database("admin").RunCommand(ctx, cmd).Err())
}
func (d mongoDatabase) drop(ctx context.Context, name string) error {
	return failure.TargetDriver(d.db.Collection(name).Drop(ctx))
}

func checkMongoIdentity(ctx context.Context, d mongoTarget, name, id string) error {
	current, err := d.inspect(ctx, name)
	if err != nil {
		return err
	}
	if current.id != id {
		return fmt.Errorf("目标集合 %s 的身份已变化，停止写入", name)
	}
	return nil
}

// Cleanup always confirms ownership, even after cancellation or a lost reply.
// Never drop the final collection, or an unrelated replacement of our staging collection.
func (t *MongoTableResult) cleanup(d mongoTarget, id string) {
	ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	name := t.TemporaryCollection
	cur, err := d.inspect(ctx, name)
	if err == nil && cur.id != "" {
		if id == "" || cur.id != id {
			err = errors.New("临时集合身份无法确认，未执行删除")
		} else {
			err = d.drop(ctx, name)
		}
	}
	if err != nil {
		t.Warnings = append(t.Warnings, fmt.Sprintf("临时集合 %s 清理失败，请人工核对: %v", name, err))
	} else {
		t.TemporaryCollection = ""
	}
}

// If rename loses its reply, determine whether the prepared UUID became
// visible. Retrying dropTarget here could destroy a concurrent replacement.
func (t *MongoTableResult) publish(ctx context.Context, d mongoTarget, id, oldID string) error {
	if err := checkMongoIdentity(ctx, d, t.TemporaryCollection, id); err != nil {
		return err
	}
	if err := checkMongoIdentity(ctx, d, t.Collection, oldID); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := d.rename(ctx, t.TemporaryCollection, t.Collection, oldID != "")
	if err == nil {
		t.TemporaryCollection = ""
		return nil
	}
	verify, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	current, checkErr := d.inspect(verify, t.Collection)
	if checkErr != nil {
		return fmt.Errorf("切换结果未知，复核失败 %v，请核对目标集合: %w", checkErr, err)
	}
	if current.id == id {
		t.TemporaryCollection = ""
		t.Warnings = append(t.Warnings, fmt.Sprintf("切换返回错误，已复核新集合 UUID 生效: %v", err))
		return nil
	}
	if current.id != oldID {
		return fmt.Errorf("切换后目标集合身份异常，请人工核对: %w", err)
	}
	return fmt.Errorf("切换失败，旧目标未替换: %w", err)
}
