import { RemovalPolicy } from 'aws-cdk-lib';
import { Cluster, KubernetesManifest, KubernetesObjectValue } from 'aws-cdk-lib/aws-eks';
import { Construct } from 'constructs';

// Made from the folder app-guard
const IMAGE = 'ghcr.io/cool-fire/app-guard:v1@sha256:0fec732880cc2bb63db08abb3919fe1f3f1fab7708c8c2947d1da62cb2328450';

// The CLI runs the apps here, and keeps their keys and the other secrets here
const APP_NAMESPACE = 'unitune-apps';

export interface AppGuardProps {
  readonly cluster: Cluster;
  /** The namespace to run in. It must exist. */
  readonly namespace: string;
  /** nodeSelector and tolerations for its pods */
  readonly placement: object;
}

/** Runs the service that checks the key of each request to an app. Ready to use once this construct is deployed. */
export class AppGuard extends Construct {
  /** Where Kourier asks it */
  readonly address: string;

  constructor(scope: Construct, id: string, props: AppGuardProps) {
    super(scope, id);

    const { cluster, namespace, placement } = props;
    const name = 'app-guard';
    const metadata = { name, namespace };
    const labels = { app: name };
    this.address = `${name}.${namespace}.svc.cluster.local:80`;

    // On an older cluster, the CLI has already created it, with apps in it. So it is never deleted here,
    // also not if this update fails: it goes away with the cluster.
    const appNamespace = new KubernetesManifest(this, 'AppNamespace', {
      cluster,
      manifest: [{ apiVersion: 'v1', kind: 'Namespace', metadata: { name: APP_NAMESPACE } }],
      overwrite: true,
      removalPolicy: RemovalPolicy.RETAIN,
    });

    const manifest = new KubernetesManifest(this, 'Manifest', {
      cluster,
      manifest: [
        { apiVersion: 'v1', kind: 'ServiceAccount', metadata },
        {
          apiVersion: 'rbac.authorization.k8s.io/v1',
          kind: 'Role',
          metadata: { name, namespace: APP_NAMESPACE },
          rules: [{ apiGroups: [''], resources: ['secrets'], verbs: ['get', 'list', 'watch'] }],
        },
        {
          apiVersion: 'rbac.authorization.k8s.io/v1',
          kind: 'RoleBinding',
          metadata: { name, namespace: APP_NAMESPACE },
          roleRef: { apiGroup: 'rbac.authorization.k8s.io', kind: 'Role', name },
          subjects: [{ kind: 'ServiceAccount', name, namespace }],
        },
        {
          apiVersion: 'v1',
          kind: 'Service',
          metadata,
          spec: { selector: labels, ports: [{ port: 80, targetPort: 8080 }] },
        },
        {
          apiVersion: 'apps/v1',
          kind: 'Deployment',
          metadata,
          spec: {
            replicas: 2,
            selector: { matchLabels: labels },
            template: {
              metadata: { labels },
              spec: {
                ...placement,
                serviceAccountName: name,
                securityContext: { runAsNonRoot: true, seccompProfile: { type: 'RuntimeDefault' } },
                topologySpreadConstraints: [
                  {
                    maxSkew: 1,
                    topologyKey: 'kubernetes.io/hostname',
                    whenUnsatisfiable: 'ScheduleAnyway',
                    labelSelector: { matchLabels: labels },
                  },
                ],
                containers: [
                  {
                    name,
                    image: IMAGE,
                    ports: [{ containerPort: 8080 }],
                    // It opens the port once it knows the keys
                    readinessProbe: { tcpSocket: { port: 8080 }, periodSeconds: 2 },
                    // Until requests go to the other copies only
                    lifecycle: { preStop: { sleep: { seconds: 5 } } },
                    resources: { requests: { cpu: '20m', memory: '32Mi' }, limits: { memory: '128Mi' } },
                    securityContext: {
                      allowPrivilegeEscalation: false,
                      readOnlyRootFilesystem: true,
                      capabilities: { drop: ['ALL'] },
                    },
                  },
                ],
              },
            },
          },
        },
      ],
    });
    manifest.node.addDependency(appNamespace);

    // Waits until a copy runs, as kubectl does not
    const running = new KubernetesObjectValue(this, 'Running', {
      cluster,
      objectType: 'deployment',
      objectName: name,
      objectNamespace: namespace,
      jsonPath: '.status.availableReplicas',
    });
    running.node.addDependency(manifest);
  }
}
