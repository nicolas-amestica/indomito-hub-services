package listarcotizacionesv1

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"go.uber.org/zap"

	"ind-hub-api-gox-sls-pri-gh/libs/shared/apperr"
	"ind-hub-api-gox-sls-pri-gh/services/api-program/domain"
	"ind-hub-api-gox-sls-pri-gh/services/api-program/functions"
)

type quotationCreator struct {
	ID    string `dynamodbav:"id"`
	Email string `dynamodbav:"email"`
}

func sharedFavorites(ctx context.Context, app *functions.App, log *zap.Logger, viewerID string, scope domain.Scope) ([]domain.FavoriteSummary, error) {
	creators, err := quotationCreators(ctx, app, viewerID)
	if err != nil {
		return nil, apperr.Internal(fmt.Errorf("no se pudieron consultar los creadores de cotizaciones: %w", err))
	}
	favorites := make([]domain.FavoriteSummary, 0)
	for _, id := range slices.Sorted(maps.Keys(creators)) {
		pk, err := userPartitionKey(id)
		if err != nil {
			return nil, err
		}
		items, err := queryFavorites(ctx, app.DDB, app.Config.ProgramsTableName, pk, scope.SKPrefix())
		if err != nil {
			return nil, err
		}
		for _, item := range favoritesFromItems(log, items) {
			item.CreatorEmail = creators[id]
			if id != viewerID {
				item.SharedOwnerID = id
			}
			favorites = append(favorites, item)
		}
	}
	sort.Slice(favorites, func(i, j int) bool {
		return favorites[i].ID > favorites[j].ID
	})
	return favorites, nil
}

func quotationCreators(ctx context.Context, app *functions.App, viewerID string) (map[string]string, error) {
	input := &dynamodb.QueryInput{
		TableName:              aws.String(app.Config.UsersTableName),
		KeyConditionExpression: aws.String("pk = :pk AND begins_with(sk, :prefix)"),
		ProjectionExpression:   aws.String("id, email"),
		ExpressionAttributeValues: map[string]types.AttributeValue{
			":pk":     &types.AttributeValueMemberS{Value: "USERS"},
			":prefix": &types.AttributeValueMemberS{Value: "USER#"},
		},
	}
	creators := map[string]string{viewerID: ""}
	for paginator := dynamodb.NewQueryPaginator(app.DDB, input); paginator.HasMorePages(); {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		var users []quotationCreator
		if err := attributevalue.UnmarshalListOfMaps(page.Items, &users); err != nil {
			return nil, err
		}
		for _, user := range users {
			if user.ID != "" {
				creators[user.ID] = user.Email
			}
		}
	}
	return creators, nil
}
