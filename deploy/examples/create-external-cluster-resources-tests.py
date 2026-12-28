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
import contextlib
import io
import sys
import os
import json
import subprocess
import tempfile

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

    def test_shell_output_is_quoted(self):
        values = {
            "ARGS": "[Configurations]\nrbd-data-pool-name = abc\n",
            "RBD_POOL_NAME": "pool$(touch subst)`touch backtick`",
            "CEPHFS_FS_NAME": 'it\'s "quoted" $PATH \\ *',
            "RGW_TLS_CERT": "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----",
            "CEPHX_KEY_GENERATION": 1,
            "CEPHFS_METADATA_POOL_NAME": "x\rtouch cr #\x1b[2K\u202e\u00e9'!$(touch esc)\x01a\\\r\n",
            "CEPHFS_POOL_NAME": "lone\ud800surrogate",
        }
        self.rjObj.out_map = dict(values)
        shell_out = self.rjObj.gen_shell_out(0)
        self.assertTrue(all(c == "\n" or c.isprintable() for c in shell_out))
        escaped = ext.bash_quote(values["CEPHFS_METADATA_POOL_NAME"])
        self.assertTrue(escaped.startswith("$'") and escaped.endswith("'"))
        self.assertNotRegex(escaped[2:-1], "['!]")
        print_values = "".join(f'printf "%s\\0" "${k}"\n' for k in values)
        with tempfile.TemporaryDirectory() as work_dir:
            result = subprocess.run(
                ["bash", "-c", shell_out + print_values],
                stdin=subprocess.DEVNULL,
                cwd=work_dir,
                env={"PATH": os.environ["PATH"]},
                capture_output=True,
                check=True,
            )
            self.assertEqual(os.listdir(work_dir), [])
        self.assertEqual(result.stderr, b"")
        self.assertEqual(
            result.stdout.decode("utf-8", errors="surrogatepass").split("\0")[:-1],
            [str(v) for v in values.values()],
        )

    def test_args_raw_and_json_quoted(self):
        rjObj = ext.RadosJSON(
            ["--rbd-data-pool-name=abc", "--skip-monitoring-endpoint", "--format=json"]
        )
        rjObj.cluster = ext.DummyRados.Rados()
        with mock.patch.object(ext.subprocess, "check_output", return_value=b""):
            json_out = json.loads(rjObj.gen_json_out(0))
        user_command = next(
            i for i in json_out if i["name"] == "external-cluster-user-command"
        )
        self.assertEqual(rjObj.out_map["ARGS"], rjObj.getFinalUsedArgs())
        self.assertEqual(user_command["data"]["args"], f'"{rjObj.getFinalUsedArgs()}"')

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

    def test_multi_data_pool_warning(self):
        cmd_key = self.rjObj.cluster.cmd_names["fs ls"]
        cmd_json_out = json.loads(self.rjObj.cluster.cmd_output_map[cmd_key])
        cmd_json_out[0]["data_pools"].insert(0, "$(touch subst)\n`touch tick`")
        cmd_json_out[0]["data_pools"].append("it's\rtouch cr #\x1b[1A$(touch esc)")
        self.rjObj.cluster.cmd_output_map[cmd_key] = json.dumps(cmd_json_out)
        stdout, stderr = io.StringIO(), io.StringIO()
        with contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
            self.rjObj.get_cephfs_data_pool_details()
        self.assertEqual(stdout.getvalue(), "")
        self.assertIn("Multiple data pools detected", stderr.getvalue())
        for pool in cmd_json_out[0]["data_pools"]:
            self.assertIn(ext.bash_quote(pool), stderr.getvalue())
        self.assertTrue(all(c == "\n" or c.isprintable() for c in stderr.getvalue()))
        with tempfile.TemporaryDirectory() as work_dir:
            subprocess.run(
                ["bash", "-c", stderr.getvalue()],
                stdin=subprocess.DEVNULL,
                cwd=work_dir,
                env={"PATH": os.environ["PATH"]},
                capture_output=True,
            )
            self.assertEqual(os.listdir(work_dir), [])

    def test_error_message_ends_before_output(self):
        self.rjObj._arg_parser.rgw_realm_name = "realm"
        stderr = io.StringIO()
        no_ceph_cli = mock.patch.object(
            ext.subprocess, "check_output", return_value=b""
        )
        with no_ceph_cli, contextlib.redirect_stderr(stderr):
            shell_out = self.rjObj.gen_shell_out(0)
        self.assertIn(
            "Please provide all the RGW multisite parameters", stderr.getvalue()
        )
        self.assertTrue(stderr.getvalue().endswith("\n"))
        self.assertTrue(shell_out.startswith("export "))

    def test_rgw_cluster_id_mismatch_message(self):
        cluster_id = "x\rtouch cr #\x1b[2K'$(touch subst)"
        stderr = io.StringIO()
        patches = mock.patch.multiple(
            self.rjObj,
            cluster=mock.DEFAULT,
            endpoint_dial=mock.Mock(return_value=("http://rgw", False, "")),
            get_fsid=mock.Mock(return_value="fsid"),
            get_rgw_fsid=mock.Mock(return_value=(cluster_id, "")),
        )
        with patches, contextlib.redirect_stderr(stderr):
            self.assertEqual(self.rjObj.validate_rgw_endpoint(True), "-1")
        self.assertIn(ext.bash_quote(cluster_id), stderr.getvalue())
        self.assertTrue(stderr.getvalue().endswith("\n"))
        self.assertTrue(all(c == "\n" or c.isprintable() for c in stderr.getvalue()))
        with tempfile.TemporaryDirectory() as work_dir:
            subprocess.run(
                ["bash", "-c", stderr.getvalue()],
                stdin=subprocess.DEVNULL,
                cwd=work_dir,
                env={"PATH": os.environ["PATH"]},
                capture_output=True,
            )
            self.assertEqual(os.listdir(work_dir), [])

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
