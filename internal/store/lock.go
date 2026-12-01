package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// LockedError is returned when the lock is held by another owner.
type LockedError struct {
	Lock Lock
}

func (e *LockedError) Error() string {
	return fmt.Sprintf("instance is locked by %q until %s (%s)",
		e.Lock.Owner, time.Unix(e.Lock.ExpiresAt, 0).UTC().Format(time.RFC3339), e.Lock.Reason)
}

// AcquireLock takes the lock atomically. It succeeds when there is no lock,
// the lock has expired or it is already held by the same owner, in which case
// the expiration is extended.
func (s *Store) AcquireLock(ctx context.Context, id, owner, reason string, ttl time.Duration, now time.Time) (Lock, error) {
	if owner == "" {
		return Lock{}, errors.New("lock owner is required")
	}
	lock := Lock{Owner: owner, Reason: reason, AcquiredAt: now.UTC(), ExpiresAt: now.Add(ttl).Unix()}
	item := key(instancePK(id), skLock)
	item["owner"] = str(lock.Owner)
	item["reason"] = str(lock.Reason)
	item["acquired_at"] = str(lock.AcquiredAt.Format(time.RFC3339Nano))
	item["expires_at"] = num(lock.ExpiresAt)

	_, err := s.api.PutItem(ctx, &dynamodb.PutItemInput{
		TableName:                           aws.String(s.table),
		Item:                                item,
		ConditionExpression:                 aws.String("attribute_not_exists(pk) OR expires_at <= :now OR #owner = :owner"),
		ExpressionAttributeNames:            map[string]string{"#owner": "owner"},
		ExpressionAttributeValues:           map[string]types.AttributeValue{":now": num(now.Unix()), ":owner": str(owner)},
		ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
	})
	if err := lockedError(err); err != nil {
		return Lock{}, fmt.Errorf("acquire lock of %s: %w", id, err)
	}
	return lock, nil
}

// ReleaseLock removes the lock if it belongs to owner. Releasing a lock that
// no longer exists is not an error.
func (s *Store) ReleaseLock(ctx context.Context, id, owner string) error {
	_, err := s.api.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName:                           aws.String(s.table),
		Key:                                 key(instancePK(id), skLock),
		ConditionExpression:                 aws.String("attribute_not_exists(pk) OR #owner = :owner"),
		ExpressionAttributeNames:            map[string]string{"#owner": "owner"},
		ExpressionAttributeValues:           map[string]types.AttributeValue{":owner": str(owner)},
		ReturnValuesOnConditionCheckFailure: types.ReturnValuesOnConditionCheckFailureAllOld,
	})
	if err := lockedError(err); err != nil {
		return fmt.Errorf("release lock of %s: %w", id, err)
	}
	return nil
}

// ForceReleaseLock removes the lock whoever owns it and returns the removed
// lock, or nil when there was none. Meant for operators only.
func (s *Store) ForceReleaseLock(ctx context.Context, id string) (*Lock, error) {
	out, err := s.api.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName:    aws.String(s.table),
		Key:          key(instancePK(id), skLock),
		ReturnValues: types.ReturnValueAllOld,
	})
	if err != nil {
		return nil, fmt.Errorf("force release lock of %s: %w", id, err)
	}
	if len(out.Attributes) == 0 {
		return nil, nil
	}
	var old Lock
	if err := attributevalue.UnmarshalMap(out.Attributes, &old); err != nil {
		return nil, fmt.Errorf("decode removed lock of %s: %w", id, err)
	}
	return &old, nil
}

func lockedError(err error) error {
	var ccf *types.ConditionalCheckFailedException
	if !errors.As(err, &ccf) {
		return err
	}
	var held Lock
	if decodeErr := attributevalue.UnmarshalMap(ccf.Item, &held); decodeErr != nil {
		return fmt.Errorf("lock held by another owner: %w", err)
	}
	return &LockedError{Lock: held}
}

func num(v int64) types.AttributeValue {
	return &types.AttributeValueMemberN{Value: strconv.FormatInt(v, 10)}
}
