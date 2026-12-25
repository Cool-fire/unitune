import { Construct } from 'constructs/lib/construct';
import * as cdk from 'aws-cdk-lib';
import { FlowLogDestination, FlowLogTrafficType, GatewayVpcEndpointAwsService, Vpc } from 'aws-cdk-lib/aws-ec2';

export class VpcStack extends cdk.Stack {
  public readonly vpc: Vpc;
  constructor(scope: Construct, id: string, props?: cdk.StackProps) {
    super(scope, id, props);

    this.vpc = new Vpc(this, 'VpcStack', {
      vpcName: 'UnituneVpc',
      maxAzs: 99, // Maximum number of Availability Zones to use
      natGateways: 2,
      // Free, and keeps S3 traffic (including ECR image layers) off the NAT gateways
      gatewayEndpoints: {
        S3: { service: GatewayVpcEndpointAwsService.S3 },
      },
      flowLogs: {
        VpcFlowlogs: {
          trafficType: FlowLogTrafficType.ALL,
          destination: FlowLogDestination.toCloudWatchLogs(),
        },
      },
    });
  }
}
