package functions

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"ind-hub-api-gox-sls-pri-gh/services/api-identity/domain"
)

var refreshModuleFields = []string{"code", "title", "category", "path", "icon", "order", "active", "endpoints", "tooltip", "color", "level", "parentCode", "isDeprecated", "createdAt"}

func readRefreshPermissionRows(ctx context.Context, a *App, pk, prefix string) ([]map[string]types.AttributeValue, error) {
	input := &dynamodb.QueryInput{
		TableName: &a.Table, ConsistentRead: aws.Bool(true),
		KeyConditionExpression:    aws.String("pk = :pk"),
		ExpressionAttributeValues: map[string]types.AttributeValue{":pk": &types.AttributeValueMemberS{Value: pk}},
	}
	if prefix != "" {
		input.KeyConditionExpression = aws.String("pk = :pk AND begins_with(sk, :sk)")
		input.ExpressionAttributeValues[":sk"] = &types.AttributeValueMemberS{Value: prefix}
	}
	var items []map[string]types.AttributeValue
	for {
		result, err := a.DDB.Query(ctx, input)
		if err != nil {
			return nil, err
		}
		items = append(items, result.Items...)
		if len(result.LastEvaluatedKey) == 0 {
			return items, nil
		}
		input.ExclusiveStartKey = result.LastEvaluatedKey
	}
}

func appendPermissionSnapshot(a *App, snapshots *[]types.TransactWriteItem, pk string, item map[string]types.AttributeValue, fields ...string) error {
	sk, ok := item["sk"].(*types.AttributeValueMemberS)
	if !ok {
		return errors.New("missing permission snapshot key")
	}
	*snapshots = append(*snapshots, refreshSnapshot(a, pk, sk.Value, item, fields...))
	return nil
}

func readRefreshLegacyModule(ctx context.Context, a *App, snapshots *[]types.TransactWriteItem, sk string, module *domain.Module) error {
	item, err := getIdentityItem(ctx, a, "MODULES", sk)
	if err != nil && !errors.Is(err, errIdentityItemMissing) {
		return err
	}
	check := refreshSnapshot(a, "MODULES", sk, item, refreshModuleFields...)
	for _, snapshot := range *snapshots {
		if reflect.DeepEqual(snapshot.ConditionCheck.Key, check.ConditionCheck.Key) {
			if !reflect.DeepEqual(snapshot, check) {
				return errIdentityItemMissing
			}
			if err != nil {
				return err
			}
			return attributevalue.UnmarshalMap(item, module)
		}
	}
	*snapshots = append(*snapshots, check)
	if err != nil {
		return err
	}
	return attributevalue.UnmarshalMap(item, module)
}

func refreshSessionData(ctx context.Context, a *App, u domain.User, checks *[]types.TransactWriteItem, writes int) (map[string]any, error) {
	item, err := getIdentityItem(ctx, a, permissionRevisionPK, permissionRevisionSK)
	if err != nil && !errors.Is(err, errIdentityItemMissing) {
		return nil, err
	}
	*checks = append(*checks, refreshSnapshot(a, permissionRevisionPK, permissionRevisionSK, item, "revision"))
	return sessionDataWithPermissions(ctx, a, u, func(ctx context.Context, a *App, code string) ([]permissionView, error) {
		var permissions []types.TransactWriteItem
		views, err := loadProfilePermissions(ctx, a, code, &permissions)
		if err != nil {
			return nil, err
		}
		if len(*checks)+len(permissions)+writes <= 100 {
			*checks = append(*checks, permissions...)
			return views, nil
		}

		// Los escritores del catálogo canónico actualizan esta revisión en la
		// misma transacción. Las filas legacy conservan su comprobación explícita.
		revision, ok := item["revision"].(*types.AttributeValueMemberN)
		if !ok {
			return nil, errPermissionSnapshotCapacity
		}
		version, err := strconv.ParseUint(revision.Value, 10, 64)
		if err != nil || version == 0 {
			return nil, errPermissionSnapshotCapacity
		}
		for _, check := range permissions {
			pk := check.ConditionCheck.Key["pk"].(*types.AttributeValueMemberS).Value
			if pk != appPK && pk != profilePermissionsPK {
				*checks = append(*checks, check)
			}
		}
		if len(*checks)+writes > 100 {
			return nil, errPermissionSnapshotCapacity
		}
		return views, nil
	})
}

var errPermissionSnapshotCapacity = errors.New("permission snapshot exceeds transaction capacity")

const (
	permissionRevisionPK = "IAM#REVISION"
	permissionRevisionSK = "PERMISSIONS"
)

func isPermissionRow(pk string) bool {
	return pk == appPK || pk == profilePermissionsPK || pk == "MODULES" || pk == "PROFILES" || strings.HasPrefix(pk, "PROFILE#")
}

// La revisión cubre cambios en la pertenencia a los resultados de Query,
// incluso la primera inserción que desplaza una fuente legacy.
func writePermissionRow(ctx context.Context, a *App, write types.TransactWriteItem) error {
	_, err := a.DDB.TransactWriteItems(ctx, &dynamodb.TransactWriteItemsInput{
		TransactItems: []types.TransactWriteItem{write, {Update: permissionRevisionUpdate(a)}},
	})
	return err
}

func permissionRevisionUpdate(a *App) *types.Update {
	return &types.Update{
		TableName:                 &a.Table,
		Key:                       identityKey(permissionRevisionPK, permissionRevisionSK),
		UpdateExpression:          aws.String("ADD #revision :one"),
		ExpressionAttributeNames:  map[string]string{"#revision": "revision"},
		ExpressionAttributeValues: map[string]types.AttributeValue{":one": numberValue(1)},
	}
}

func permissionRevisionChanged(err error, checks []types.TransactWriteItem) bool {
	key := identityKey(permissionRevisionPK, permissionRevisionSK)
	for i, check := range checks {
		if check.ConditionCheck != nil && reflect.DeepEqual(check.ConditionCheck.Key, key) {
			return transactionConditionFailedAt(err, i)
		}
	}
	return false
}
