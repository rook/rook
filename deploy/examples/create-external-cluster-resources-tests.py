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

    def test_csi_users_mgr_caps(self):
        rbd_provisioner, _ = self.rjObj.get_rbd_provisioner_caps_and_entity(0)
        self.assertEqual(rbd_provisioner["mgr"], "profile rbd")
        rbd_node, _ = self.rjObj.get_rbd_node_caps_and_entity(0)
        self.assertNotIn("mgr", rbd_node)
        cephfs_provisioner, _ = self.rjObj.get_cephfs_provisioner_caps_and_entity(0)
        self.assert_cephfs_mgr_caps(
            cephfs_provisioner["mgr"],
            ext.CEPHFS_PROVISIONER_MGR_COMMANDS + ext.NFS_PROVISIONER_MGR_COMMANDS,
            "",
        )
        cephfs_node, _ = self.rjObj.get_cephfs_node_caps_and_entity(0)
        self.assertEqual(
            cephfs_node["mgr"],
            'allow command "fs subvolume getpath", '
            'allow command "fs subvolume info", '
            'allow command "fs subvolume metadata set", '
            'allow command "fs subvolume snapshot info", '
            'allow command "fs subvolume snapshot metadata set"',
        )

        self.rjObj._arg_parser.restricted_auth_permission = True
        self.rjObj._arg_parser.k8s_cluster_name = "tenanta"
        self.rjObj._arg_parser.cephfs_filesystem_name = "myfs"
        rbd_provisioner, _ = self.rjObj.get_rbd_provisioner_caps_and_entity(0)
        self.assertEqual(rbd_provisioner["mgr"], "profile rbd pool=abc")
        self.rjObj._arg_parser.rados_namespace = "ns1"
        rbd_provisioner, _ = self.rjObj.get_rbd_provisioner_caps_and_entity(0)
        self.assertEqual(rbd_provisioner["mgr"], "profile rbd pool=abc namespace=ns1")
        # with an erasure coded data pool, the images are in the metadata pool
        self.rjObj._arg_parser.rbd_metadata_ec_pool_name = "abc-metadata"
        rbd_provisioner, _ = self.rjObj.get_rbd_provisioner_caps_and_entity(0)
        self.assertEqual(
            rbd_provisioner["mgr"], "profile rbd pool=abc-metadata namespace=ns1"
        )
        self.rjObj._arg_parser.rados_namespace = ""
        rbd_provisioner, _ = self.rjObj.get_rbd_provisioner_caps_and_entity(0)
        self.assertEqual(rbd_provisioner["mgr"], "profile rbd pool=abc-metadata")
        cephfs_provisioner, _ = self.rjObj.get_cephfs_provisioner_caps_and_entity(0)
        self.assert_cephfs_mgr_caps(
            cephfs_provisioner["mgr"], ext.CEPHFS_PROVISIONER_MGR_COMMANDS, "myfs"
        )
        cephfs_node, _ = self.rjObj.get_cephfs_node_caps_and_entity(0)
        self.assert_cephfs_mgr_caps(
            cephfs_node["mgr"], ext.CEPHFS_NODE_MGR_COMMANDS, "myfs"
        )

        # without a filesystem name, a restricted user is not limited to one filesystem,
        # and a restricted provisioner gets no nfs commands either way
        self.rjObj._arg_parser.cephfs_filesystem_name = ""
        cephfs_node, _ = self.rjObj.get_cephfs_node_caps_and_entity(0)
        self.assert_cephfs_mgr_caps(
            cephfs_node["mgr"], ext.CEPHFS_NODE_MGR_COMMANDS, ""
        )
        cephfs_provisioner, _ = self.rjObj.get_cephfs_provisioner_caps_and_entity(0)
        self.assert_cephfs_mgr_caps(
            cephfs_provisioner["mgr"], ext.CEPHFS_PROVISIONER_MGR_COMMANDS, ""
        )

    def test_csi_mgr_command_lists(self):
        # these are what ceph-csi sends; the tests above build their expectations from them
        self.assertEqual(
            ext.CEPHFS_PROVISIONER_MGR_COMMANDS,
            [
                "fs clone status",
                "fs quiesce",
                "fs subvolume create",
                "fs subvolume getpath",
                "fs subvolume info",
                "fs subvolume metadata ls",
                "fs subvolume metadata rm",
                "fs subvolume metadata set",
                "fs subvolume pin",
                "fs subvolume resize",
                "fs subvolume rm",
                "fs subvolume snapshot clone",
                "fs subvolume snapshot create",
                "fs subvolume snapshot info",
                "fs subvolume snapshot metadata rm",
                "fs subvolume snapshot metadata set",
                "fs subvolume snapshot rm",
            ],
        )
        self.assertEqual(
            ext.NFS_PROVISIONER_MGR_COMMANDS,
            [
                "nfs export apply",
                "nfs export create cephfs",
                "nfs export delete",
                "nfs export info",
                "nfs export rm",
            ],
        )

    def assert_cephfs_mgr_caps(self, mgr_caps, commands, cephfs_filesystem):
        scope = f" with vol_name={cephfs_filesystem}" if cephfs_filesystem else ""
        self.assertEqual(
            mgr_caps.split(", "),
            [f'allow command "{command}"{scope}' for command in commands],
        )
        for command in commands:
            self.assertTrue(command.startswith(("fs ", "nfs export ")), command)
            self.assertNotIn("authorize", command)
            self.assertNotIn("fs volume", command)

    def test_upgrade_replaces_csi_mgr_caps(self):
        self.rjObj = ext.RadosJSON(
            ["--upgrade", "--rbd-data-pool-name=abc", "--format=json"]
        )
        self.rjObj.cluster = ext.DummyRados.Rados()
        sent = {}

        def fake_cmd(cmd_json):
            if cmd_json["prefix"] == "auth get":
                old = {"mon": "allow r", "mgr": "allow rw", "osd": "allow rw"}
                return 0, [{"caps": old}], ""
            sent[cmd_json["entity"]] = dict(
                zip(cmd_json["caps"][::2], cmd_json["caps"][1::2])
            )
            return 0, [], ""

        self.rjObj._common_cmd_json_gen = fake_cmd
        self.rjObj._arg_parser.rgw_pool_prefix = "default"
        for user in [
            "client.csi-rbd-provisioner",
            "client.csi-rbd-node",
            "client.healthchecker",
        ]:
            self.rjObj.upgrade_user_permissions(user, 0)
        # a CSI user's mgr cap is replaced, unless the script grants it none
        self.assertEqual(sent["client.csi-rbd-provisioner"]["mgr"], "profile rbd")
        self.assertEqual(sent["client.csi-rbd-node"]["mgr"], "allow rw")
        # other caps, and every cap of other users, are still appended to
        self.assertTrue(
            sent["client.csi-rbd-provisioner"]["osd"].startswith("allow rw, ")
        )
        self.assertTrue(sent["client.healthchecker"]["mgr"].startswith("allow rw, "))

    def upgrade_and_record(self, args, users, generation=0):
        self.rjObj.shutdown()
        self.rjObj = ext.RadosJSON(["--upgrade", "--format=json"] + args)
        self.rjObj.shutdown()
        self.rjObj.cluster = ext.DummyRados.Rados()
        self.rjObj._arg_parser.rgw_pool_prefix = "default"
        sent = {}

        def fake_cmd(cmd_json):
            if cmd_json["prefix"] == "auth get":
                if cmd_json["entity"] not in users:
                    return 0, [], ""
                old = {"mon": "allow r", "mgr": "allow rw", "osd": "allow rw"}
                return 0, [{"caps": old}], ""
            sent[cmd_json["entity"]] = dict(
                zip(cmd_json["caps"][::2], cmd_json["caps"][1::2])
            )
            return 0, [], ""

        self.rjObj._common_cmd_json_gen = fake_cmd
        self.rjObj.upgrade_users_permissions(generation)
        return sent

    def test_upgrade_restricted_run_keeps_default_users_mgr_caps(self):
        tenant_user = "client.csi-cephfs-provisioner-tenanta-myfs"
        sent = self.upgrade_and_record(
            [
                "--restricted-auth-permission=true",
                "--rbd-data-pool-name=abc",
                "--k8s-cluster-name=tenanta",
                "--cephfs-filesystem-name=myfs",
                f"--run-as-user={tenant_user}",
            ],
            [
                "client.csi-cephfs-provisioner",
                "client.csi-rbd-provisioner",
                tenant_user,
            ],
        )
        # the tenant's scoped caps must not replace the default users' mgr cap
        self.assertTrue(
            sent["client.csi-cephfs-provisioner"]["mgr"].startswith("allow rw, ")
        )
        self.assertTrue(
            sent["client.csi-rbd-provisioner"]["mgr"].startswith("allow rw, ")
        )
        # but they do replace the tenant's own
        self.assertEqual(
            sent[tenant_user]["mgr"],
            ext.cephfs_mgr_caps(ext.CEPHFS_PROVISIONER_MGR_COMMANDS, "myfs"),
        )

    def test_upgrade_visits_prior_generations(self):
        users = [f"client.csi-rbd-provisioner.{g}" for g in (1, 2, 3)]
        sent = self.upgrade_and_record(
            ["--rbd-data-pool-name=abc"], users, generation=3
        )
        for user in users:
            self.assertEqual(sent[user]["mgr"], "profile rbd")

    def test_upgrade_unrestricted_run_replaces_restricted_user_mgr_caps(self):
        tenant_user = "client.csi-cephfs-provisioner-tenanta-myfs"
        sent = self.upgrade_and_record([f"--run-as-user={tenant_user}"], [tenant_user])
        # without --restricted-auth-permission the unrestricted caps replace "allow rw"
        self.assertEqual(
            sent[tenant_user]["mgr"],
            ext.cephfs_mgr_caps(
                ext.CEPHFS_PROVISIONER_MGR_COMMANDS + ext.NFS_PROVISIONER_MGR_COMMANDS
            ),
        )

    def test_upgrade_run_as_user_only_named_key(self):
        base = "client.csi-cephfs-node-tenanta-myfs"
        users = [base, f"{base}.1", f"{base}.2"]
        restricted = [
            "--restricted-auth-permission=true",
            "--rbd-data-pool-name=abc",
            "--k8s-cluster-name=tenanta",
            "--cephfs-filesystem-name=myfs",
        ]
        cases = [
            (restricted, ext.cephfs_mgr_caps(ext.CEPHFS_NODE_MGR_COMMANDS, "myfs")),
            (
                ["--rbd-data-pool-name=abc"],
                ext.cephfs_mgr_caps(ext.CEPHFS_NODE_MGR_COMMANDS),
            ),
        ]
        for flags, mgr in cases:
            sent = self.upgrade_and_record(
                flags + [f"--run-as-user={base}.2"], users, 2
            )
            # earlier keys of a restricted user are upgraded by naming each of them
            self.assertEqual(sent[f"{base}.2"]["mgr"], mgr)
            self.assertNotIn(base, sent)
            self.assertNotIn(f"{base}.1", sent)

    def test_upgrade_dotted_filesystem_name(self):
        # a filesystem named "myfs.2" must not be taken for generation 2 of "myfs"
        flags = [
            "--restricted-auth-permission=true",
            "--rbd-data-pool-name=abc",
            "--k8s-cluster-name=ta",
            "--cephfs-filesystem-name=myfs.2",
        ]
        dotted = "client.csi-cephfs-provisioner-ta-myfs.2"
        sent = self.upgrade_and_record(flags + [f"--run-as-user={dotted}"], [dotted], 1)
        self.assertEqual(
            sent[dotted]["mgr"],
            ext.cephfs_mgr_caps(ext.CEPHFS_PROVISIONER_MGR_COMMANDS, "myfs.2"),
        )
        other = "client.csi-cephfs-provisioner-ta-myfs"
        sent = self.upgrade_and_record(flags + [f"--run-as-user={other}"], [other], 0)
        self.assertTrue(sent[other]["mgr"].startswith("allow rw, "))

    def test_upgrade_rejects_dry_run(self):
        with self.assertRaises(ext.ExecutionFailureException):
            self.upgrade_and_record(["--dry-run"], [])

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
