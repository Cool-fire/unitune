package aws

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/servicequotas"
)

// "Running On-Demand G and VT instances", counted in vCPUs
const gpuMachineQuota = "L-DB2E81BA"

// smallestGPUMachine returns the vCPUs of the smallest AWS machine with this many GPUs.
// No machine has 2, 3, 5, 6 or 7.
func smallestGPUMachine(gpuType string, gpus int) int {
	switch {
	case gpus <= 1:
		return 4 // g4dn.xlarge, g5.xlarge, g6.xlarge, g6e.xlarge
	case gpus <= 4:
		return 48 // 12xlarge
	case gpuType == "t4":
		return 96 // g4dn.metal
	default:
		return 192 // 48xlarge
	}
}

// CheckGPUQuota returns an error if AWS does not let this account start a machine with these GPUs.
// It only warns if it cannot read the limit.
func CheckGPUQuota(ctx context.Context, cfg aws.Config, gpuType string, gpus int) error {
	result, err := servicequotas.NewFromConfig(cfg).GetServiceQuota(ctx, &servicequotas.GetServiceQuotaInput{
		ServiceCode: aws.String("ec2"),
		QuotaCode:   aws.String(gpuMachineQuota),
	})
	if err == nil && (result.Quota == nil || result.Quota.Value == nil) {
		err = errors.New("AWS returned no value")
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not check the AWS limit for GPU machines, going on without: %v\n", err)
		return nil
	}

	limit, needed := *result.Quota.Value, smallestGPUMachine(gpuType, gpus)
	if limit >= float64(needed) {
		return nil
	}
	return fmt.Errorf("AWS lets this account run GPU machines with %g vCPUs in %s, but the smallest one with %d %s needs %d.\n"+
		`Request at least %d for "Running On-Demand G and VT instances": https://%s.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/%s`,
		limit, cfg.Region, gpus, strings.ToUpper(gpuType), needed, needed, cfg.Region, gpuMachineQuota)
}
