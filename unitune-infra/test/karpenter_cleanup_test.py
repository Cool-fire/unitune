"""Run from the repo root: python3 unitune-infra/test/karpenter_cleanup_test.py"""

import pathlib
import sys
import unittest
from unittest import mock

# The Lambda runtime provides boto3, so tests do not need it installed
sys.modules['boto3'] = mock.MagicMock()
sys.dont_write_bytecode = True
sys.path.insert(0, str(pathlib.Path(__file__).parents[1] / 'lib/constructs/k8s/karpenter-cleanup'))
import index


class FakeEc2:
    """One running Karpenter node and two of its interfaces, the second still attached at first."""

    def __init__(self):
        self.instances = {'i-1'}
        self.interfaces = {'eni-1': 'available', 'eni-2': 'in-use'}
        self.calls = []

    def describe_instances(self, Filters):
        assert {'Name': 'tag:kubernetes.io/cluster/c', 'Values': ['owned']} in Filters
        return {'Reservations': [{'Instances': [{'InstanceId': i} for i in self.instances]}]}

    def terminate_instances(self, InstanceIds):
        self.calls.append(('terminate', *InstanceIds))
        self.instances -= set(InstanceIds)

    def describe_network_interfaces(self, Filters):
        assert {'Name': 'tag:cluster.k8s.amazonaws.com/name', 'Values': ['c']} in Filters
        found = [{'NetworkInterfaceId': k, 'Status': v} for k, v in self.interfaces.items()]
        self.interfaces = dict.fromkeys(self.interfaces, 'available')
        return {'NetworkInterfaces': found}

    def delete_network_interface(self, NetworkInterfaceId):
        self.calls.append(('delete', NetworkInterfaceId))
        del self.interfaces[NetworkInterfaceId]


class CleanupTest(unittest.TestCase):
    def run_handler(self, request_type, ec2=None):
        ec2, iam = ec2 or FakeEc2(), mock.MagicMock()
        clients = {'ec2': ec2, 'iam': iam}
        event = {'RequestType': request_type, 'ResourceProperties': {'ClusterName': 'c', 'Region': 'r'}}
        with (
            mock.patch.object(index.boto3, 'client', lambda name, **_: clients[name]),
            mock.patch.object(index.time, 'sleep'),
        ):
            index.handler(event, None)
        return ec2.calls

    def test_delete_removes_nodes_then_their_interfaces(self):
        self.assertEqual(
            self.run_handler('Delete'), [('terminate', 'i-1'), ('delete', 'eni-1'), ('delete', 'eni-2')]
        )

    def test_a_failed_step_does_not_skip_the_rest(self):
        ec2 = FakeEc2()
        ec2.describe_instances = mock.Mock(side_effect=Exception('throttled'))
        self.assertEqual(self.run_handler('Delete', ec2), [('delete', 'eni-1'), ('delete', 'eni-2')])

    def test_create_and_update_delete_nothing(self):
        self.assertEqual(self.run_handler('Create'), [])
        self.assertEqual(self.run_handler('Update'), [])

    def test_gives_up_on_an_interface_that_stays_attached(self):
        ec2 = mock.MagicMock()
        ec2.describe_network_interfaces.return_value = {
            'NetworkInterfaces': [{'NetworkInterfaceId': 'eni-1', 'Status': 'in-use'}]
        }
        with mock.patch.object(index.boto3, 'client', return_value=ec2):
            self.assertFalse(index.cleanup_network_interfaces('c', 'r', timeout=0))
        ec2.delete_network_interface.assert_not_called()


if __name__ == '__main__':
    unittest.main()
