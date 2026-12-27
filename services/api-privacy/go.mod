module ind-hub-api-gox-sls-pri-gh/services/api-privacy

go 1.25.0

require (
	github.com/aws/aws-lambda-go v1.48.0
	github.com/aws/aws-sdk-go-v2 v1.47.5
	github.com/aws/aws-sdk-go-v2/service/dynamodb v1.68.0
	github.com/oklog/ulid/v2 v2.1.2
	ind-hub-api-gox-sls-pri-gh/libs v0.0.0
)

require (
	github.com/aws/aws-sdk-go-v2/internal/configsources v1.5.8 // indirect
	github.com/aws/aws-sdk-go-v2/internal/endpoints/v2 v2.8.8 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/accept-encoding v1.13.21 // indirect
	github.com/aws/aws-sdk-go-v2/service/internal/endpoint-discovery v1.13.3 // indirect
	github.com/aws/smithy-go v1.28.7 // indirect
)

replace ind-hub-api-gox-sls-pri-gh/libs => ../../libs
