"""
Copyright 2022 The Rook Authors. All rights reserved.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at
        http://www.apache.org/licenses/LICENSE-2.0
Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
"""

import unittest
from unittest import mock

# This package is available since python 3.x and this is the unit test so backward compatibility will not be an issue.
import importlib
import sys
import os
import json

file_path = os.path.dirname(__file__)
sys.path.append(file_path)

ext = importlib.import_module("create-external-cluster-resources")

################################################
##################### TEST #####################
################################################
# inorder to test the package,
# cd <script_directory>
# python3 -m unittest --verbose <script_name_without_dot_py>


class TestRadosJSON(unittest.TestCase):
    def setUp(self):
        print("\nI am in setup")
        self.rjObj = ext.RadosJSON(
            [
                "--rbd-data-pool-name=abc",
                "--rgw-endpoint=10.10.212.122:9000",
                "--format=json",
            ]
        )
        # for testing, we are using 'DummyRados' object
        self.rjObj.cluster = ext.DummyRados.Rados()

    def tearDown(self):
        print("\nI am tearing down the setup\n")
        self.rjObj.shutdown()

    def test_method_main_output(self):
        print("JSON Output")
        self.rjObj._arg_parser.format = "json"
        self.rjObj.main()
        print("\n\nShell Output")
        self.rjObj._arg_parser.format = "bash"
        self.rjObj.main()
        print("\n\nNon compatible output (--abcd)")
        try:
            self.rjObj._arg_parser.format = "abcd"
            self.rjObj.main()
            self.fail("Function should have thrown an Exception")
        except ext.ExecutionFailureException as err:
            print(f"Exception thrown successfully: {err}")

    def test_method_create_cephCSIKeyring_cephFSProvisioner(self):
        csiKeyring = self.rjObj.create_cephCSIKeyring_user(
            "client.csi-cephfs-provisioner", 0
        )
        print(f"cephCSIKeyring without restricting it to a metadata pool. {csiKeyring}")
        self.rjObj._arg_parser.restricted_auth_permission = True
        self.rjObj._arg_parser.k8s_cluster_name = "openshift-storage"
        csiKeyring = self.rjObj.create_cephCSIKeyring_user(
            "client.csi-cephfs-provisioner", 0
        )
        print(f"cephCSIKeyring for a specific cluster. {csiKeyring}")
        self.rjObj._arg_parser.cephfs_filesystem_name = "myfs"
        csiKeyring = self.rjObj.create_cephCSIKeyring_user(
            "client.csi-cephfs-provisioner", 0
        )
        print(f"cephCSIKeyring for a specific metadata pool and cluster. {csiKeyring}")

    def test_non_zero_return_and_error(self):
        self.rjObj.cluster.return_val = 1
        self.rjObj.cluster.err_message = "Dummy Error"
        try:
            self.rjObj.create_checkerKey("client.healthchecker", 0)
            self.fail("Failed to raise an exception, 'ext.ExecutionFailureException'")
        except ext.ExecutionFailureException as err:
            print(f"Successfully thrown error.\nError: {err}")

    def test_multi_filesystem_scenario(self):
        cmd_key = self.rjObj.cluster.cmd_names["fs ls"]
        cmd_out = self.rjObj.cluster.cmd_output_map[cmd_key]
        cmd_json_out = json.loads(cmd_out)
        second_fs_details = dict(cmd_json_out[0])
        second_fs_details["name"] += "-2"
        cmd_json_out.append(second_fs_details)
        self.rjObj.cluster.cmd_output_map[cmd_key] = json.dumps(cmd_json_out)
        # multiple filesystem present,
        # but no specific '--cephfs-filesystem-name' argument provided
        try:
            self.rjObj.get_cephfs_data_pool_details()
            print("As we are returning silently, no error thrown as expected")
        except ext.ExecutionFailureException as err:
            self.fail(
                f"Supposed to get returned silently, but instead error thrown: {err}"
            )
        # pass an existing filesystem name
        try:
            self.rjObj._arg_parser.cephfs_filesystem_name = second_fs_details["name"]
            self.rjObj.get_cephfs_data_pool_details()
        except ext.ExecutionFailureException as err:
            self.fail(f"Should not have thrown error: {err}")
        # pass a non-existing filesystem name
        try:
            self.rjObj._arg_parser.cephfs_filesystem_name += "-non-existing-fs-name"
            self.rjObj.get_cephfs_data_pool_details()
            self.fail("An Exception was expected to be thrown")
        except ext.ExecutionFailureException as err:
            print(f"Successfully thrown error: {err}")
        # empty file-system array
        try:
            self.rjObj.cluster.cmd_output_map[cmd_key] = json.dumps([])
            self.rjObj.get_cephfs_data_pool_details()
            self.fail("An Exception was expected to be thrown")
        except ext.ExecutionFailureException as err:
            print(f"Successfully thrown error: {err}")

    def test_multi_data_pool_scenario(self):
        cmd_key = self.rjObj.cluster.cmd_names["fs ls"]
        cmd_out = self.rjObj.cluster.cmd_output_map[cmd_key]
        cmd_json_out = json.loads(cmd_out)
        first_fs_details = cmd_json_out[0]
        new_data_pool_name = "myfs-data1"
        first_fs_details["data_pools"].append(new_data_pool_name)
        print(f"Modified JSON Cmd Out: {cmd_json_out}")
        self.rjObj._arg_parser.cephfs_data_pool_name = new_data_pool_name
        self.rjObj.cluster.cmd_output_map[cmd_key] = json.dumps(cmd_json_out)
        self.rjObj.get_cephfs_data_pool_details()
        # use a non-existing data-pool-name
        bad_data_pool_name = "myfs-data3"
        self.rjObj._arg_parser.cephfs_data_pool_name = bad_data_pool_name
        try:
            self.rjObj.get_cephfs_data_pool_details()
            self.fail("An Exception was expected to be thrown")
        except ext.ExecutionFailureException as err:
            print(f"Successfully thrown error: {err}")
        # empty data-pool scenario
        first_fs_details["data_pools"] = []
        self.rjObj.cluster.cmd_output_map[cmd_key] = json.dumps(cmd_json_out)
        try:
            self.rjObj.get_cephfs_data_pool_details()
            self.fail("An Exception was expected to be thrown")
        except ext.ExecutionFailureException as err:
            print(f"Successfully thrown error: {err}")

    def test_valid_rgw_endpoint(self):
        self.rjObj._invalid_endpoint("10.10.212.133:8000")
        # invalid port
        try:
            self.rjObj._invalid_endpoint("10.10.212.133:238000")
            self.fail("An Exception was expected to be thrown")
        except ext.ExecutionFailureException as err:
            print(f"Successfully thrown error: {err}")

    def test_upgrade_user_permissions(self):
        self.rjObj = ext.RadosJSON(
            [
                "--upgrade",
                "--run-as-user=client.csi-cephfs-provisioner",
                "--format=json",
            ]
        )
        # for testing, we are using 'DummyRados' object
        self.rjObj.cluster = ext.DummyRados.Rados()
        self.rjObj._arg_parser.rgw_pool_prefix = "default"
        self.rjObj.main()

    def new_upgrade_rados_json(self, flags, user):
        self.rjObj = ext.RadosJSON(
            ["--upgrade", f"--run-as-user={user}", "--format=json"] + flags
        )
        # tests call this many times, and leaving every real connection open
        # exhausts the toolbox's threads
        self.rjObj.shutdown()
        self.rjObj.cluster = ext.DummyRados.Rados()

    def upgrade_csi_user(self, flags, user, existing_caps, generation=0):
        """
        Runs upgrade_user_permissions for a user holding existing_caps and returns the
        caps it sets. The 'auth caps' commands it sends are left in self.auth_caps_cmds,
        so a test can check that a failed upgrade sent none.
        """
        self.new_upgrade_rados_json(flags, user)
        self.rjObj.cluster.cmd_output_map[
            json.dumps(
                {"entity": user, "format": "json", "prefix": "auth get"},
                sort_keys=True,
            )
        ] = json.dumps(
            [
                {
                    "entity": user,
                    "key": "AQDFkbNeft5bFRAATndLNUSEKruozxiZi3lrdA==",
                    "caps": existing_caps,
                }
            ]
        )
        self.auth_caps_cmds = []
        dummy_mon_command = self.rjObj.cluster.mon_command

        def mon_command(cmd, out):
            json_cmd = json.loads(cmd)
            if json_cmd["prefix"] == "auth caps":
                self.auth_caps_cmds.append(json_cmd)
                return 0, "", ""
            return dummy_mon_command(cmd, out)

        self.rjObj.cluster.mon_command = mon_command
        self.rjObj.upgrade_user_permissions(user, generation)
        self.assertEqual(len(self.auth_caps_cmds), 1)
        self.assertEqual(self.auth_caps_cmds[0]["entity"], user)
        caps = self.auth_caps_cmds[0]["caps"]
        return dict(zip(caps[0::2], caps[1::2]))

    def test_is_restricted_csi_user(self):
        for user in [
            "client.csi-rbd-node-rookstorage-replicapool",
            "client.csi-rbd-node-rookstorage-replicapool.1",
            "client.csi-rbd-provisioner-rookstorage-replicapool-ns1",
            "client.csi-cephfs-node-rookstorage",
            "client.csi-cephfs-provisioner-rookstorage-myfs.12",
        ]:
            self.assertTrue(ext.RadosJSON.is_restricted_csi_user(user), user)
        for user in [
            "client.csi-rbd-node",
            "client.csi-rbd-node.1",
            "client.csi-rbd-provisioner",
            "client.csi-cephfs-node.3",
            "client.csi-cephfs-provisioner",
            "client.csi-rbd-node-",
            "client.csi-rbd-node-.1",
            "client.csi-rbd-nodes",
            "client.healthchecker",
            "client.healthchecker-rookstorage",
            "client.admin",
        ]:
            self.assertFalse(ext.RadosJSON.is_restricted_csi_user(user), user)

    def test_upgrade_restricted_rbd_node_resets_osd(self):
        flags = ["--rbd-data-pool-name=replicapool", "--k8s-cluster-name=rookstorage"]
        caps = self.upgrade_csi_user(
            flags,
            "client.csi-rbd-node-rookstorage-replicapool",
            {
                "mon": "profile rbd",
                "osd": "profile rbd pool=replicapool, profile rbd",
            },
        )
        self.assertEqual(caps["osd"], "profile rbd pool=replicapool")
        self.assertEqual(caps["mon"], "profile rbd, allow command 'osd blocklist'")

        # the user's own generation suffix names it, not the run-wide generation
        for user, generation in [
            ("client.csi-rbd-node-rookstorage-replicapool", 2),
            ("client.csi-rbd-node-rookstorage-replicapool.2", 0),
        ]:
            caps = self.upgrade_csi_user(
                flags,
                user,
                {"mon": "profile rbd", "osd": "profile rbd"},
                generation,
            )
            self.assertEqual(caps["osd"], "profile rbd pool=replicapool")

    def test_upgrade_restricted_rbd_provisioner(self):
        flags = ["--rbd-data-pool-name=replicapool", "--k8s-cluster-name=rookstorage"]
        caps = self.upgrade_csi_user(
            flags,
            "client.csi-rbd-provisioner-rookstorage-replicapool",
            {
                "mon": "profile rbd",
                "mgr": "allow rw",
                "osd": "profile rbd pool=replicapool, profile rbd",
            },
        )
        self.assertEqual(caps["osd"], "profile rbd pool=replicapool")
        self.assertEqual(caps["mon"], "profile rbd, allow command 'osd blocklist'")

        caps = self.upgrade_csi_user(
            flags + ["--rados-namespace=ns1"],
            "client.csi-rbd-provisioner-rookstorage-replicapool-ns1",
            {
                "mon": "profile rbd",
                "mgr": "allow rw",
                "osd": "profile rbd pool=replicapool namespace=ns1, profile rbd",
            },
        )
        self.assertEqual(caps["osd"], "profile rbd pool=replicapool namespace=ns1")

    def test_upgrade_restricted_cephfs_users(self):
        # mon "allow r" is what these users got before 'osd blocklist' was added,
        # and provisioners got no mds cap before it was set to "allow *"
        for user, existing_osd, want_osd, existing_mds in [
            (
                "client.csi-cephfs-node-rookstorage-myfs",
                "allow rw tag cephfs *=myfs, allow rw tag cephfs *=*",
                "allow rw tag cephfs *=myfs",
                "allow rw",
            ),
            (
                "client.csi-cephfs-provisioner-rookstorage-myfs",
                "allow rw tag cephfs metadata=myfs, allow rw tag cephfs metadata=*",
                "allow rw tag cephfs metadata=myfs",
                "",
            ),
        ]:
            existing_caps = {"mon": "allow r", "mgr": "allow rw", "osd": existing_osd}
            if existing_mds:
                existing_caps["mds"] = existing_mds
            caps = self.upgrade_csi_user(
                ["--k8s-cluster-name=rookstorage", "--cephfs-filesystem-name=myfs"],
                user,
                existing_caps,
            )
            rebuilt, _ = self.rjObj.get_csi_caps_and_entity(user, 0, True)
            self.assertEqual(caps["osd"], want_osd, user)
            self.assertEqual(caps["mon"], rebuilt["mon"], user)
            self.assertEqual(caps["mds"], rebuilt["mds"], user)

        # without a filesystem, mds and mon are still appended to
        for user, existing_osd, want_mds in [
            (
                "client.csi-cephfs-node-rookstorage",
                "allow rw tag cephfs *=*",
                "allow r, allow rw",
            ),
            (
                "client.csi-cephfs-provisioner-rookstorage",
                "allow rw tag cephfs metadata=*",
                "allow r, allow *",
            ),
        ]:
            caps = self.upgrade_csi_user(
                ["--k8s-cluster-name=rookstorage"],
                user,
                {
                    "mon": "allow r, allow command 'fs status'",
                    "mgr": "allow rw",
                    "osd": existing_osd,
                    "mds": "allow r",
                },
            )
            self.assertEqual(caps["osd"], existing_osd, user)
            self.assertEqual(
                caps["mon"],
                "allow r, allow command 'fs status', allow command 'osd blocklist'",
                user,
            )
            self.assertEqual(caps["mds"], want_mds, user)

    def test_upgrade_restricted_user_with_mismatched_flags(self):
        user = "client.csi-rbd-node-rookstorage-replicapool"
        existing_caps = {"mon": "profile rbd", "osd": "profile rbd pool=replicapool"}
        for flags, rebuilt in [
            (
                ["--rbd-data-pool-name=otherpool", "--k8s-cluster-name=rookstorage"],
                "client.csi-rbd-node-rookstorage-otherpool",
            ),
            (
                ["--rbd-data-pool-name=replicapool", "--k8s-cluster-name=othercluster"],
                "client.csi-rbd-node-othercluster-replicapool",
            ),
        ]:
            with self.assertRaises(ext.ExecutionFailureException) as ctx:
                self.upgrade_csi_user(flags, user, existing_caps)
            self.assertIn(f"'{rebuilt}'", str(ctx.exception))
            self.assertIn(f"'{user}'", str(ctx.exception))
            self.assertEqual(self.auth_caps_cmds, [])

        # a single filesystem names the user even when it was created without the flag
        user = "client.csi-cephfs-node-rookstorage-myfs"
        with self.assertRaises(ext.ExecutionFailureException) as ctx:
            self.upgrade_csi_user(
                ["--k8s-cluster-name=rookstorage"],
                user,
                {"mon": "allow r", "osd": "allow rw tag cephfs *=myfs"},
            )
        self.assertIn("'client.csi-cephfs-node-rookstorage'", str(ctx.exception))
        self.assertIn("Pass --cephfs-filesystem-name", str(ctx.exception))
        self.assertEqual(self.auth_caps_cmds, [])

        user = "client.csi-cephfs-node-rookstorage"
        with self.assertRaises(ext.ExecutionFailureException) as ctx:
            self.upgrade_csi_user(
                ["--k8s-cluster-name=rookstorage", "--cephfs-filesystem-name=myfs"],
                user,
                {"mon": "allow r", "osd": "allow rw tag cephfs *=*"},
            )
        self.assertIn("'client.csi-cephfs-node-rookstorage-myfs'", str(ctx.exception))
        self.assertIn(
            "created without --cephfs-filesystem-name, so drop it", str(ctx.exception)
        )
        self.assertNotIn("Pass --cephfs-filesystem-name", str(ctx.exception))
        self.assertEqual(self.auth_caps_cmds, [])

    def test_upgrade_restricted_user_keeps_grants_it_cannot_rebuild(self):
        cases = [
            (
                "EC metadata pool added by hand",
                [
                    "--rbd-data-pool-name=ecdata",
                    "--rbd-metadata-ec-pool-name=ecmeta",
                    "--k8s-cluster-name=rookstorage",
                ],
                "client.csi-rbd-node-rookstorage-ecdata",
                "profile rbd pool=ecdata, profile rbd pool=ecmeta",
                ["profile rbd pool=ecmeta"],
            ),
            (
                "mistyped pool behind an alias",
                [
                    "--rbd-data-pool-name=tenantb.rbd",
                    "--alias-rbd-data-pool-name=tenanta",
                    "--k8s-cluster-name=rookstorage",
                ],
                "client.csi-rbd-node-rookstorage-tenanta",
                "profile rbd pool=tenanta.rbd",
                ["profile rbd pool=tenanta.rbd"],
            ),
            (
                "namespace in the name, pool-wide grant",
                [
                    "--rbd-data-pool-name=replicapool",
                    "--rados-namespace=radosnamespace",
                    "--k8s-cluster-name=rookstorage",
                ],
                "client.csi-rbd-node-rookstorage-replicapool-radosnamespace",
                "profile rbd pool=replicapool",
                ["profile rbd pool=replicapool"],
            ),
            (
                "filesystem read as part of the cluster name",
                ["--k8s-cluster-name=rookstorage-myfs"],
                "client.csi-cephfs-node-rookstorage-myfs",
                "allow rw tag cephfs *=myfs",
                ["allow rw tag cephfs *=myfs"],
            ),
        ]
        for name, flags, user, existing_osd, dropped in cases:
            with self.assertRaises(ext.ExecutionFailureException, msg=name) as ctx:
                self.upgrade_csi_user(
                    flags, user, {"mon": "allow r", "osd": existing_osd}
                )
            for grant in dropped:
                self.assertIn(f"'{grant}'", str(ctx.exception), name)
            self.assertIn("ceph auth caps", str(ctx.exception), name)
            self.assertEqual(self.auth_caps_cmds, [], name)
            self.assertIs(self.rjObj._arg_parser.restricted_auth_permission, False)

    def test_upgrade_restricted_user_repairs_widened_osd(self):
        for flags, user, existing_osd, want_osd in [
            (
                [
                    "--rbd-data-pool-name=replicapool",
                    "--rados-namespace=ns1",
                    "--k8s-cluster-name=rookstorage",
                ],
                "client.csi-rbd-provisioner-rookstorage-replicapool-ns1",
                "profile rbd, profile rbd pool=replicapool namespace=ns1, profile rbd",
                "profile rbd pool=replicapool namespace=ns1",
            ),
            (
                ["--k8s-cluster-name=rookstorage", "--cephfs-filesystem-name=myfs"],
                "client.csi-cephfs-provisioner-rookstorage-myfs",
                "allow rw tag cephfs metadata=*, allow rw tag cephfs metadata=myfs",
                "allow rw tag cephfs metadata=myfs",
            ),
        ]:
            caps = self.upgrade_csi_user(
                flags, user, {"mon": "allow r", "osd": existing_osd}
            )
            self.assertEqual(caps["osd"], want_osd, user)

    def test_upgrade_restricted_cephfs_mds_mon_unchanged_by_current_builders(self):
        flags = ["--k8s-cluster-name=rookstorage", "--cephfs-filesystem-name=myfs"]
        for user in [
            "client.csi-cephfs-node-rookstorage-myfs",
            "client.csi-cephfs-provisioner-rookstorage-myfs",
        ]:
            self.new_upgrade_rados_json(flags, user)
            rebuilt, _ = self.rjObj.get_csi_caps_and_entity(user, 0, True)
            unrestricted, _ = self.rjObj.get_csi_caps_and_entity(user, 0, False)
            # a user holding what the builders give, scoped or not, keeps it as is
            # whenever the builders give mds and mon the same scope either way
            for existing in [rebuilt, unrestricted]:
                existing_caps = {
                    "mon": existing["mon"],
                    "osd": rebuilt["osd"],
                    "mds": existing["mds"],
                }
                caps = self.upgrade_csi_user(flags, user, existing_caps)
                self.assertEqual(caps["mon"], rebuilt["mon"], user)
                self.assertEqual(caps["mds"], rebuilt["mds"], user)
                if rebuilt["mon"] == unrestricted["mon"]:
                    self.assertEqual(caps["mon"], existing_caps["mon"], user)
                if rebuilt["mds"] == unrestricted["mds"]:
                    self.assertEqual(caps["mds"], existing_caps["mds"], user)

    def scope_cephfs_builders_to_filesystem(self):
        """
        Patches the CephFS cap builders to scope the restricted mds and mon caps to the
        filesystem, so the upgrade can be tested against builders that do.
        """

        def scoped(builder, mds):
            def scoped_builder(rados_json, generation):
                caps, entity = builder(rados_json, generation)
                filesystem_name = rados_json._arg_parser.cephfs_filesystem_name
                if (
                    rados_json._arg_parser.restricted_auth_permission
                    and filesystem_name
                ):
                    caps["mon"] = (
                        f"allow r fsname={filesystem_name}, allow command 'osd blocklist'"
                    )
                    caps["mds"] = f"{mds} fsname={filesystem_name}"
                return caps, entity

            return scoped_builder

        provisioner = mock.patch.object(
            ext.RadosJSON,
            "get_cephfs_provisioner_caps_and_entity",
            scoped(ext.RadosJSON.get_cephfs_provisioner_caps_and_entity, "allow rws"),
        )
        node = mock.patch.object(
            ext.RadosJSON,
            "get_cephfs_node_caps_and_entity",
            scoped(ext.RadosJSON.get_cephfs_node_caps_and_entity, "allow rw"),
        )
        provisioner.start()
        self.addCleanup(provisioner.stop)
        node.start()
        self.addCleanup(node.stop)

    def test_upgrade_restricted_cephfs_resets_scoped_mds_mon(self):
        self.scope_cephfs_builders_to_filesystem()
        flags = ["--k8s-cluster-name=rookstorage", "--cephfs-filesystem-name=myfs"]
        for user, existing_osd, existing_mds, want_mds in [
            (
                "client.csi-cephfs-node-rookstorage-myfs",
                "allow rw tag cephfs *=myfs",
                "allow rw",
                "allow rw fsname=myfs",
            ),
            (
                "client.csi-cephfs-provisioner-rookstorage-myfs",
                "allow rw tag cephfs metadata=myfs",
                "allow *",
                "allow rws fsname=myfs",
            ),
        ]:
            for existing_mon in ["allow r, allow command 'osd blocklist'", "allow r"]:
                caps = self.upgrade_csi_user(
                    flags,
                    user,
                    {
                        "mon": existing_mon,
                        "mgr": "allow rw",
                        "osd": existing_osd,
                        "mds": existing_mds,
                    },
                )
                self.assertEqual(
                    caps["mon"],
                    "allow r fsname=myfs, allow command 'osd blocklist'",
                    user,
                )
                self.assertEqual(caps["mds"], want_mds, user)
                self.assertEqual(caps["osd"], existing_osd, user)
                self.assertIs(self.rjObj._arg_parser.restricted_auth_permission, False)

        user = "client.csi-cephfs-node-rookstorage-myfs"
        for cap, existing_caps, hand_grant in [
            (
                "mds",
                {
                    "mon": "allow r",
                    "osd": "allow rw tag cephfs *=myfs",
                    "mds": "allow rw, allow rw fsname=otherfs",
                },
                "allow rw fsname=otherfs",
            ),
            (
                "mon",
                {
                    "mon": "allow r, allow command 'fs status'",
                    "osd": "allow rw tag cephfs *=myfs",
                    "mds": "allow rw",
                },
                "allow command 'fs status'",
            ),
        ]:
            with self.assertRaises(ext.ExecutionFailureException) as ctx:
                self.upgrade_csi_user(flags, user, existing_caps)
            self.assertIn(f"'{hand_grant}' from its {cap} cap", str(ctx.exception))
            self.assertEqual(self.auth_caps_cmds, [])
            self.assertIs(self.rjObj._arg_parser.restricted_auth_permission, False)

        # without a filesystem, mds and mon are still appended to
        caps = self.upgrade_csi_user(
            ["--k8s-cluster-name=rookstorage"],
            "client.csi-cephfs-node-rookstorage",
            {"mon": "allow r", "osd": "allow rw tag cephfs *=*", "mds": "allow r"},
        )
        self.assertEqual(caps["mds"], "allow r, allow rw")
        self.assertEqual(caps["mon"], "allow r, allow command 'osd blocklist'")

    def test_upgrade_legacy_restricted_cephfs_node(self):
        flags = ["--k8s-cluster-name=rookstorage", "--cephfs-filesystem-name=myfs"]
        user = "client.csi-cephfs-node-rookstorage-myfs"
        for existing_osd in [
            "allow rw tag cephfs data=myfs",
            "allow rw tag cephfs data=myfs, allow rw tag cephfs *=*",
        ]:
            caps = self.upgrade_csi_user(
                flags, user, {"mon": "allow r", "osd": existing_osd}
            )
            self.assertEqual(caps["osd"], "allow rw tag cephfs *=myfs", existing_osd)

        with self.assertRaises(ext.ExecutionFailureException) as ctx:
            self.upgrade_csi_user(
                flags,
                user,
                {
                    "mon": "allow r",
                    "osd": "allow rw tag cephfs data=myfs, allow rw tag cephfs data=otherfs",
                },
            )
        self.assertIn("'allow rw tag cephfs data=otherfs'", str(ctx.exception))
        self.assertNotIn("'allow rw tag cephfs data=myfs'", str(ctx.exception))
        self.assertEqual(self.auth_caps_cmds, [])

        # only the node user ever held the legacy grant
        with self.assertRaises(ext.ExecutionFailureException) as ctx:
            self.upgrade_csi_user(
                flags,
                "client.csi-cephfs-provisioner-rookstorage-myfs",
                {"mon": "allow r", "osd": "allow rw tag cephfs data=myfs"},
            )
        self.assertIn("'allow rw tag cephfs data=myfs'", str(ctx.exception))
        self.assertEqual(self.auth_caps_cmds, [])

    def test_upgrade_restricted_user_named_with_trailing_number(self):
        flags = ["--rbd-data-pool-name=replicapool", "--k8s-cluster-name=rookstorage"]
        existing_caps = {
            "mon": "profile rbd",
            "osd": "profile rbd pool=replicapool namespace=team.2, profile rbd",
        }
        for user in [
            "client.csi-rbd-node-rookstorage-replicapool-team.2",
            "client.csi-rbd-node-rookstorage-replicapool-team.2.1",
        ]:
            caps = self.upgrade_csi_user(
                flags + ["--rados-namespace=team.2"], user, existing_caps
            )
            self.assertEqual(
                caps["osd"], "profile rbd pool=replicapool namespace=team.2", user
            )

        caps = self.upgrade_csi_user(
            flags,
            "client.csi-rbd-node-rookstorage-replicapool.1",
            {"mon": "profile rbd", "osd": "profile rbd pool=replicapool, profile rbd"},
        )
        self.assertEqual(caps["osd"], "profile rbd pool=replicapool")

    def test_upgrade_default_csi_users_append(self):
        for user, generation in [
            ("client.csi-rbd-node", 0),
            ("client.csi-rbd-node", 2),
            ("client.csi-rbd-node.2", 2),
        ]:
            caps = self.upgrade_csi_user(
                [],
                user,
                {"mon": "profile rbd", "osd": "allow r pool=foo"},
                generation,
            )
            self.assertEqual(caps["osd"], "allow r pool=foo, profile rbd", user)
            self.assertEqual(
                caps["mon"], "profile rbd, allow command 'osd blocklist'", user
            )

    def test_upgrade_restores_restricted_auth_permission(self):
        user = "client.csi-rbd-node-rookstorage-replicapool"
        existing_caps = {"mon": "profile rbd", "osd": "profile rbd pool=replicapool"}
        flags = ["--rbd-data-pool-name=replicapool", "--k8s-cluster-name=rookstorage"]
        self.upgrade_csi_user(flags, user, existing_caps)
        self.assertIs(self.rjObj._arg_parser.restricted_auth_permission, False)

        self.upgrade_csi_user(
            flags + ["--restricted-auth-permission=true"], user, existing_caps
        )
        self.assertEqual(self.rjObj._arg_parser.restricted_auth_permission, "true")

        # missing --rbd-data-pool-name makes the restricted caps builder raise
        with self.assertRaises(ext.ExecutionFailureException):
            self.upgrade_csi_user(
                ["--k8s-cluster-name=rookstorage"], user, existing_caps
            )
        self.assertIs(self.rjObj._arg_parser.restricted_auth_permission, False)

        with self.assertRaises(ext.ExecutionFailureException):
            self.upgrade_csi_user(
                ["--rbd-data-pool-name=otherpool", "--k8s-cluster-name=rookstorage"],
                user,
                existing_caps,
            )
        self.assertIs(self.rjObj._arg_parser.restricted_auth_permission, False)

    def test_monitoring_endpoint_validation(self):
        self.rjObj = ext.RadosJSON(["--rbd-data-pool-name=abc", "--format=json"])
        self.rjObj.cluster = ext.DummyRados.Rados()

        valid_ip_ports = [
            ("10.22.31.131", "3534"),
            ("10.177.3.81", ""),
            ("", ""),
            ("", "9092"),
        ]
        for each_ip_port_pair in valid_ip_ports:
            # reset monitoring ip and port
            self.rjObj._arg_parser.monitoring_endpoint = ""
            self.rjObj._arg_parser.monitoring_endpoint_port = ""
            new_mon_ip, new_mon_port = each_ip_port_pair
            check_ip_val = self.rjObj.cluster.dummy_host_ip_map.get(
                new_mon_ip, new_mon_ip
            )
            check_port_val = ext.RadosJSON.DEFAULT_MONITORING_ENDPOINT_PORT
            if new_mon_ip:
                self.rjObj._arg_parser.monitoring_endpoint = new_mon_ip
            if new_mon_port:
                check_port_val = new_mon_port
                self.rjObj._arg_parser.monitoring_endpoint_port = new_mon_port
            # for testing, we are using 'DummyRados' object
            mon_ips, mon_port = self.rjObj.get_active_and_standby_mgrs()
            mon_ip = mon_ips.split(",")[0]
            if check_ip_val and check_ip_val != mon_ip:
                self.fail(f"Expected IP: {check_ip_val}, Returned IP: {mon_ip}")
            if check_port_val and check_port_val != mon_port:
                self.fail(f"Expected Port: {check_port_val}, Returned Port: {mon_port}")
            print(f"MonIP: {mon_ip}, MonPort: {mon_port}")

        invalid_ip_ports = [
            ("", "91943"),
            ("10.177.3.81", "90320"),
            ("", "73422"),
            ("10.232.12.8", "90922"),
        ]
        for each_ip_port_pair in invalid_ip_ports:
            # reset the command-line monitoring args
            self.rjObj._arg_parser.monitoring_endpoint = ""
            self.rjObj._arg_parser.monitoring_endpoint_port = ""
            new_mon_ip, new_mon_port = each_ip_port_pair
            if new_mon_ip:
                self.rjObj._arg_parser.monitoring_endpoint = new_mon_ip
            if new_mon_port:
                self.rjObj._arg_parser.monitoring_endpoint_port = new_mon_port
            try:
                mon_ip, mon_port = self.rjObj.get_active_and_standby_mgrs()
                print(f"[Wrong] MonIP: {mon_ip}, MonPort: {mon_port}")
                self.fail("An exception was expected")
            except ext.ExecutionFailureException as err:
                print(f"Exception thrown successfully: {err}")

    def test_skip_monitoring_endpoint_no_prometheus(self):
        cmd_key = '{"format": "json", "prefix": "status"}'
        cmd_out = self.rjObj.cluster.cmd_output_map[cmd_key]
        cmd_json_out = json.loads(cmd_out)
        del cmd_json_out["mgrmap"]["services"]["prometheus"]
        self.rjObj.cluster.cmd_output_map[cmd_key] = json.dumps(cmd_json_out)

        endpoint = ""
        port = ""
        try:
            endpoint, port = self.rjObj.get_active_and_standby_mgrs()
            self.fail("An Exception was expected to be thrown")
        except ext.ExecutionFailureException as err:
            print(f"Successfully thrown error: {err}")

        if endpoint != "" or port != "":
            self.fail("Expected monitoring endpoint and port to be empty")

        try:
            self.rjObj.main()
            self.fail("An Exception was expected to be thrown")
        except ext.ExecutionFailureException as err:
            print(f"Successfully thrown error: {err}")

        if self.rjObj.out_map["MONITORING_ENDPOINT"] != "":
            self.fail("MONITORING_ENDPOINT should be empty")

        if self.rjObj.out_map["MONITORING_ENDPOINT_PORT"] != "":
            self.fail("MONITORING_ENDPOINT_PORT should be empty")

    def test_skip_monitoring_endpoint(self):
        self.rjObj._arg_parser.skip_monitoring_endpoint = True
        self.rjObj.main()

        if self.rjObj.out_map["MONITORING_ENDPOINT"] != "":
            self.fail("MONITORING_ENDPOINT should be empty")

        if self.rjObj.out_map["MONITORING_ENDPOINT_PORT"] != "":
            self.fail("MONITORING_ENDPOINT_PORT should be empty")

    def test_v2_port_enable(self):
        self.rjObj = ext.RadosJSON(
            ["--rbd-data-pool-name=abc", "--v2-port-enable", "--format=json"]
        )
        self.rjObj.cluster = ext.DummyRados.Rados()
        # for testing, we are using 'DummyRados' object
        mon_data = self.rjObj.get_ceph_external_mon_data()
        mon_ip = mon_data.split("=")[1]
        mon_port = mon_ip.split(":")[-1]
        if mon_port != "3300":
            self.fail(f"Expected Port: 3300, Returned Port: {mon_port}")
        print(f"MonPort: {mon_port}")
