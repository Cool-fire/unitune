import { Duration } from 'aws-cdk-lib';
import { Cluster, HelmChart, KubernetesManifest, Nodegroup } from 'aws-cdk-lib/aws-eks';
import { Construct } from 'constructs';

const KNATIVE_OPERATOR_VERSION = '1.24.2';
const KNATIVE_SERVING_VERSION = '1.24';

// Everything Knative and Kourier run in the cluster. The last two are one-off setup jobs.
const KNATIVE_WORKLOADS = [
  'activator',
  'autoscaler',
  'autoscaler-hpa',
  'controller',
  'webhook',
  'net-kourier-controller',
  '3scale-kourier-gateway',
  'storage-version-migration-serving-',
  'cleanup-serving-',
];

export interface KnativeProps {
  readonly cluster: Cluster;
  /** The always-on nodes that Knative runs on */
  readonly nodegroup: Nodegroup;
  /** The registry that holds the app images, e.g. 123456789012.dkr.ecr.us-east-1.amazonaws.com */
  readonly imageRegistry: string;
}

/**
 * Installs Knative Serving, which runs the deployed apps and scales them with traffic,
 * and Kourier, which routes requests from one shared load balancer to the right app.
 */
export class Knative extends Construct {
  constructor(scope: Construct, id: string, props: KnativeProps) {
    super(scope, id);

    const { cluster, nodegroup, imageRegistry } = props;

    // Karpenter only removes empty nodes, so Knative must stay off the nodes that run apps
    const placement = {
      nodeSelector: { 'eks.amazonaws.com/nodegroup': nodegroup.nodegroupName },
      tolerations: [{ key: 'CriticalAddonsOnly', operator: 'Exists' }],
    };

    const operatorChart = new HelmChart(this, 'OperatorChart', {
      cluster,
      chart: 'knative-operator',
      repository: 'https://knative.github.io/operator',
      version: `v${KNATIVE_OPERATOR_VERSION}`,
      release: 'knative-operator',
      namespace: 'knative-operator',
      wait: true,
      timeout: Duration.minutes(10),
      values: {
        knative_operator: {
          knative_operator: placement,
          operator_webhook: placement,
        },
      },
    });

    // Deleting a namespace waits for everything in it, including Kourier's load balancer.
    // A load balancer that outlives the cluster would block the deletion of the VPC.
    const namespace = new KubernetesManifest(this, 'Namespace', {
      cluster,
      manifest: [{ apiVersion: 'v1', kind: 'Namespace', metadata: { name: 'knative-serving' } }],
    });

    // The operator reads this object and installs Knative Serving and Kourier to match it
    const serving = new KubernetesManifest(this, 'Serving', {
      cluster,
      manifest: [
        {
          apiVersion: 'operator.knative.dev/v1beta1',
          kind: 'KnativeServing',
          metadata: { name: 'knative-serving', namespace: 'knative-serving' },
          spec: {
            version: KNATIVE_SERVING_VERSION,
            ingress: { kourier: { enabled: true } },
            config: {
              network: { 'ingress-class': 'kourier.ingress.networking.knative.dev' },
              deployment: {
                // Every build has its own tag, so Knative does not need ECR access to look up digests
                'registries-skipping-tag-resolving': imageRegistry,
                // An app that waits for Karpenter to add a machine has not failed
                'pod-is-always-schedulable': 'true',
              },
              // Lets an app choose its type of GPU and Nydus. Turning these off again would break the apps that use them
              features: {
                'kubernetes.podspec-nodeselector': 'enabled',
                'kubernetes.podspec-runtimeclassname': 'enabled',
              },
            },
            services: [
              {
                name: 'kourier',
                annotations: {
                  'service.beta.kubernetes.io/aws-load-balancer-type': 'nlb',
                  // App URLs use the address of one zone, which may have no node of its own
                  'service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled': 'true',
                },
              },
            ],
            workloads: KNATIVE_WORKLOADS.map((name) => ({ name, ...placement })),
          },
        },
      ],
    });

    // Deletion runs in reverse: the operator must still be running to remove Knative Serving
    serving.node.addDependency(operatorChart, namespace);
  }
}
