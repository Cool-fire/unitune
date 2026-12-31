package aws

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/ecr/types"
)

const maxImagesPerDelete = 100 // ECR's limit

// ECRRegistry returns the address of the account's image registry in a region
func ECRRegistry(accountID, region string) string {
	return fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", accountID, region)
}

// DeleteImages removes the tags from an ECR repository. ECR deletes an image with its last tag.
// Tags that are already gone are not an error. It returns how many it removed, and with an error also the tags that may be left.
func DeleteImages(ctx context.Context, cfg aws.Config, repository string, tags []string) (int, []string, error) {
	client := ecr.NewFromConfig(cfg)
	deleted := 0
	gone := map[string]bool{}
	left := func() []string {
		return slices.DeleteFunc(slices.Clone(tags), func(tag string) bool { return gone[tag] })
	}
	var errs []error
	for batch := range slices.Chunk(tags, maxImagesPerDelete) {
		input := &ecr.BatchDeleteImageInput{RepositoryName: &repository}
		for _, tag := range batch {
			input.ImageIds = append(input.ImageIds, types.ImageIdentifier{ImageTag: &tag})
		}
		result, err := client.BatchDeleteImage(ctx, input)
		if err != nil {
			return deleted, left(), errors.Join(append(errs, err)...)
		}
		deleted += len(result.ImageIds)
		for _, image := range result.ImageIds {
			gone[aws.ToString(image.ImageTag)] = true
		}
		for _, failure := range result.Failures {
			tag := ""
			if failure.ImageId != nil {
				tag = aws.ToString(failure.ImageId.ImageTag)
			}
			if failure.FailureCode == types.ImageFailureCodeImageNotFound {
				gone[tag] = true
				continue
			}
			errs = append(errs, fmt.Errorf("%s: %s", tag, aws.ToString(failure.FailureReason)))
		}
	}
	if len(errs) > 0 {
		return deleted, left(), errors.Join(errs...)
	}
	return deleted, nil, nil
}
