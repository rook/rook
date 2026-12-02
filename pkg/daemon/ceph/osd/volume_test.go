/*
Copyright 2018 The Rook Authors. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package osd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/coreos/pkg/capnslog"
	"github.com/pkg/errors"
	"github.com/rook/rook/pkg/clusterd"
	cephclient "github.com/rook/rook/pkg/daemon/ceph/client"
	oposd "github.com/rook/rook/pkg/operator/ceph/cluster/osd"
	"github.com/rook/rook/pkg/operator/ceph/cluster/osd/config"
	cephver "github.com/rook/rook/pkg/operator/ceph/version"
	"github.com/rook/rook/pkg/operator/test"
	exectest "github.com/rook/rook/pkg/util/exec/test"
	"github.com/rook/rook/pkg/util/sys"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var initializeBlockPVCTestResult = `
 Volume group "ceph-bceae560-85b1-4a87-9375-6335fb760c8c" successfully created
 Logical volume "osd-block-2ac8edb0-0d2e-4d8f-a6cc-4c972d56079c" created.
`

var cephVolumeLVMTestResult = `{
    "0": [
        {
            "devices": [
                "/dev/sdb"
            ],
            "lv_name": "osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "lv_path": "/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "lv_size": "<8.00g",
            "lv_tags": "ceph.block_device=/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894,ceph.block_uuid=X39Wps-Qewq-d8LV-kj2p-ZqC3-IFQn-C35sV7,ceph.cephx_lockbox_secret=,ceph.cluster_fsid=4bfe8b72-5e69-4330-b6c0-4d914db8ab89,ceph.cluster_name=ceph,ceph.crush_device_class=None,ceph.encrypted=0,ceph.osd_fsid=dbe407e0-c1cb-495e-b30a-02e01de6c8ae,ceph.osd_id=0,ceph.type=block,ceph.vdo=0",
            "lv_uuid": "X39Wps-Qewq-d8LV-kj2p-ZqC3-IFQn-C35sV7",
            "name": "osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "path": "/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "tags": {
                "ceph.block_device": "/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
                "ceph.block_uuid": "X39Wps-Qewq-d8LV-kj2p-ZqC3-IFQn-C35sV7",
                "ceph.cephx_lockbox_secret": "",
                "ceph.cluster_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
                "ceph.cluster_name": "ceph",
                "ceph.crush_device_class": "None",
                "ceph.encrypted": "0",
                "ceph.osd_fsid": "dbe407e0-c1cb-495e-b30a-02e01de6c8ae",
                "ceph.osd_id": "0",
                "ceph.type": "block",
                "ceph.vdo": "0"
            },
            "type": "block",
            "vg_name": "ceph-93550251-f76c-4219-a33f-df8805de7b9e"
        }
    ],
    "1": [
        {
            "devices": [
                "/dev/sdc"
            ],
            "lv_name": "osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "lv_path": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "lv_size": "<8.00g",
            "lv_tags": "ceph.block_device=/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0,ceph.block_uuid=tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk,ceph.cephx_lockbox_secret=,ceph.cluster_fsid=4bfe8b72-5e69-4330-b6c0-4d914db8ab89,ceph.cluster_name=ceph,ceph.crush_device_class=None,ceph.encrypted=0,ceph.osd_fsid=265d47ca-3e3c-4ef2-ac83-a44b7fb7feee,ceph.osd_id=1,ceph.type=block,ceph.vdo=0",
            "lv_uuid": "tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk",
            "name": "osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "path": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "tags": {
                "ceph.block_device": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
                "ceph.block_uuid": "tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk",
                "ceph.cephx_lockbox_secret": "",
                "ceph.cluster_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
                "ceph.cluster_name": "ceph",
                "ceph.crush_device_class": "None",
                "ceph.encrypted": "0",
                "ceph.osd_fsid": "265d47ca-3e3c-4ef2-ac83-a44b7fb7feee",
                "ceph.osd_id": "1",
                "ceph.type": "block",
                "ceph.vdo": "0"
            },
            "type": "block",
            "vg_name": "ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42"
        }
    ]
}
`

var cephVolumeTestResultMultiCluster = `{
    "0": [
        {
            "devices": [
                "/dev/sdb"
            ],
            "lv_name": "osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "lv_path": "/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "lv_size": "<8.00g",
            "lv_tags": "ceph.block_device=/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894,ceph.block_uuid=X39Wps-Qewq-d8LV-kj2p-ZqC3-IFQn-C35sV7,ceph.cephx_lockbox_secret=,ceph.cluster_fsid=4bfe8b72-5e69-4330-b6c0-4d914db8ab89,ceph.cluster_name=ceph,ceph.crush_device_class=None,ceph.encrypted=0,ceph.osd_fsid=dbe407e0-c1cb-495e-b30a-02e01de6c8ae,ceph.osd_id=0,ceph.type=block,ceph.vdo=0",
            "lv_uuid": "X39Wps-Qewq-d8LV-kj2p-ZqC3-IFQn-C35sV7",
            "name": "osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "path": "/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "tags": {
                "ceph.block_device": "/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
                "ceph.block_uuid": "X39Wps-Qewq-d8LV-kj2p-ZqC3-IFQn-C35sV7",
                "ceph.cephx_lockbox_secret": "",
                "ceph.cluster_fsid": "451267e6-883f-4936-8dff-080d781c67d5",
                "ceph.cluster_name": "ceph",
                "ceph.crush_device_class": "None",
                "ceph.encrypted": "0",
                "ceph.osd_fsid": "dbe407e0-c1cb-495e-b30a-02e01de6c8ae",
                "ceph.osd_id": "0",
                "ceph.type": "block",
                "ceph.vdo": "0"
            },
            "type": "block",
            "vg_name": "ceph-93550251-f76c-4219-a33f-df8805de7b9e"
        },

        {
            "devices": [
                "/dev/sdc"
            ],
            "lv_name": "osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "lv_path": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "lv_size": "<8.00g",
            "lv_tags": "ceph.block_device=/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0,ceph.block_uuid=tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk,ceph.cephx_lockbox_secret=,ceph.cluster_fsid=4bfe8b72-5e69-4330-b6c0-4d914db8ab89,ceph.cluster_name=ceph,ceph.crush_device_class=None,ceph.encrypted=0,ceph.osd_fsid=265d47ca-3e3c-4ef2-ac83-a44b7fb7feee,ceph.osd_id=1,ceph.type=block,ceph.vdo=0",
            "lv_uuid": "tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk",
            "name": "osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "path": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "tags": {
                "ceph.block_device": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
                "ceph.block_uuid": "tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk",
                "ceph.cephx_lockbox_secret": "",
                "ceph.cluster_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
                "ceph.cluster_name": "ceph",
                "ceph.crush_device_class": "None",
                "ceph.encrypted": "0",
                "ceph.osd_fsid": "265d47ca-3e3c-4ef2-ac83-a44b7fb7feee",
                "ceph.osd_id": "1",
                "ceph.type": "block",
                "ceph.vdo": "0"
            },
            "type": "block",
            "vg_name": "ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42"
        }
    ]
}
`

var cephVolumeTestResultMultiClusterMultiOSD = `{
    "0": [
        {
            "devices": [
                "/dev/sdb"
            ],
            "lv_name": "osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "lv_path": "/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "lv_size": "<8.00g",
            "lv_tags": "ceph.block_device=/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894,ceph.block_uuid=X39Wps-Qewq-d8LV-kj2p-ZqC3-IFQn-C35sV7,ceph.cephx_lockbox_secret=,ceph.cluster_fsid=4bfe8b72-5e69-4330-b6c0-4d914db8ab89,ceph.cluster_name=ceph,ceph.crush_device_class=None,ceph.encrypted=0,ceph.osd_fsid=dbe407e0-c1cb-495e-b30a-02e01de6c8ae,ceph.osd_id=0,ceph.type=block,ceph.vdo=0",
            "lv_uuid": "X39Wps-Qewq-d8LV-kj2p-ZqC3-IFQn-C35sV7",
            "name": "osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "path": "/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
            "tags": {
                "ceph.block_device": "/dev/ceph-93550251-f76c-4219-a33f-df8805de7b9e/osd-data-d1cb42c3-60f6-4347-82eb-3188dc3df894",
                "ceph.block_uuid": "X39Wps-Qewq-d8LV-kj2p-ZqC3-IFQn-C35sV7",
                "ceph.cephx_lockbox_secret": "",
                "ceph.cluster_fsid": "451267e6-883f-4936-8dff-080d781c67d5",
                "ceph.cluster_name": "ceph",
                "ceph.crush_device_class": "None",
                "ceph.encrypted": "0",
                "ceph.osd_fsid": "dbe407e0-c1cb-495e-b30a-02e01de6c8ae",
                "ceph.osd_id": "0",
                "ceph.type": "block",
                "ceph.vdo": "0"
            },
            "type": "block",
            "vg_name": "ceph-93550251-f76c-4219-a33f-df8805de7b9e"
        },

        {
            "devices": [
                "/dev/sdc"
            ],
            "lv_name": "osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "lv_path": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "lv_size": "<8.00g",
            "lv_tags": "ceph.block_device=/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0,ceph.block_uuid=tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk,ceph.cephx_lockbox_secret=,ceph.cluster_fsid=4bfe8b72-5e69-4330-b6c0-4d914db8ab89,ceph.cluster_name=ceph,ceph.crush_device_class=None,ceph.encrypted=0,ceph.osd_fsid=265d47ca-3e3c-4ef2-ac83-a44b7fb7feee,ceph.osd_id=1,ceph.type=block,ceph.vdo=0",
            "lv_uuid": "tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk",
            "name": "osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "path": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "tags": {
                "ceph.block_device": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
                "ceph.block_uuid": "tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk",
                "ceph.cephx_lockbox_secret": "",
                "ceph.cluster_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
                "ceph.cluster_name": "ceph",
                "ceph.crush_device_class": "None",
                "ceph.encrypted": "0",
                "ceph.osd_fsid": "265d47ca-3e3c-4ef2-ac83-a44b7fb7feee",
                "ceph.osd_id": "1",
                "ceph.type": "block",
                "ceph.vdo": "0"
            },
            "type": "block",
            "vg_name": "ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42"
        }
    ],
    "1": [
        {
            "devices": [
                "/dev/sdc"
            ],
            "lv_name": "osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "lv_path": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "lv_size": "<8.00g",
            "lv_tags": "ceph.block_device=/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0,ceph.block_uuid=tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk,ceph.cephx_lockbox_secret=,ceph.cluster_fsid=4bfe8b72-5e69-4330-b6c0-4d914db8ab89,ceph.cluster_name=ceph,ceph.crush_device_class=None,ceph.encrypted=0,ceph.osd_fsid=265d47ca-3e3c-4ef2-ac83-a44b7fb7feee,ceph.osd_id=1,ceph.type=block,ceph.vdo=0",
            "lv_uuid": "tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk",
            "name": "osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "path": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
            "tags": {
                "ceph.block_device": "/dev/ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42/osd-data-5100eb6b-3a61-4fc1-80ee-86aec275b8b0",
                "ceph.block_uuid": "tpdiTi-9Ozq-SrWi-p6od-LohX-s4U0-n2V0vk",
                "ceph.cephx_lockbox_secret": "",
                "ceph.cluster_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
                "ceph.cluster_name": "ceph",
                "ceph.crush_device_class": "None",
                "ceph.encrypted": "0",
                "ceph.osd_fsid": "265d47ca-3e3c-4ef2-ac83-a44b7fb7feee",
                "ceph.osd_id": "1",
                "ceph.type": "block",
                "ceph.vdo": "0"
            },
            "type": "block",
            "vg_name": "ceph-dfb1ca03-eb4f-4a5f-84b4-f4734aaefd42"
        }
    ]
}
`

var cephVolumeRAWTestResult = `{
    "0": {
        "ceph_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
        "device": "/dev/vdb",
        "osd_id": 0,
        "osd_uuid": "c03d7353-96e5-4a41-98de-830dfff97d06",
        "type": "bluestore"
    },
    "1": {
        "ceph_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
        "device": "/dev/vdc",
        "osd_id": 1,
        "osd_uuid": "62132914-e779-48cf-8f55-fbc9692c8ce5",
        "type": "bluestore"
    }
}
`

var cephVolumeRAWEncryptedTestResult = `{
    "0": {
        "ceph_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
        "device": "/dev/mapper/set2-data-0jkntr-block-dmcrypt",
        "osd_id": 0,
        "osd_uuid": "c03d7353-96e5-4a41-98de-830dfff97d06",
        "type": "bluestore"
    },
    "1": {
        "ceph_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
        "device": "/dev/mapper/set3-data-0sc77p-block-dmcrypt",
        "osd_id": 1,
        "osd_uuid": "62132914-e779-48cf-8f55-fbc9692c8ce5",
        "type": "bluestore"
    }
}
`

var cephVolumeRawPartitionTestResult = `{
	"0": {
        "ceph_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
        "device": "/dev/vdb1",
        "osd_id": 0,
        "osd_uuid": "c03d7353-96e5-4a41-98de-830dfff97d06",
        "type": "bluestore"
    }
}`

// ceph-volume raw list reports the device via an LVM symlink (/dev/rhel/ceph-data)
// while the inventory RealPath is /dev/mapper/rhel-ceph--data.
var cephVolumeRAWLVMSymlinkTestResult = `{
    "0": {
        "ceph_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
        "device": "/dev/rhel/ceph-data",
        "osd_id": 0,
        "osd_uuid": "c03d7353-96e5-4a41-98de-830dfff97d06",
        "type": "bluestore"
    }
}
`

func createPVCAvailableDevices() *DeviceOsdMapping {
	devices := &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"data": {
				Data:     -1,
				Metadata: nil,
				Config: DesiredDevice{
					Name:               "/mnt/set1-data-0-rpf2k",
					OSDsPerDevice:      1,
					MetadataDevice:     "",
					DatabaseSizeMB:     0,
					DeviceClass:        "",
					IsFilter:           false,
					IsDevicePathFilter: false,
				},
				PersistentDevicePaths: []string{
					"/dev/rook-vg/rook-lv1",
					"/dev/mapper/rook--vg-rook--lv1",
					"/dev/disk/by-id/dm-name-rook--vg-rook--lv1",
					"/dev/disk/by-id/dm-uuid-LVM-4BOeIsrVP5O2J36cVqMSJNLEcwGIrqSF12RyWdpUaiCuAqOa1hAmD6EUYTO6dyD1",
				},
			},
		},
	}

	return devices
}

func TestConfigureCVDevices(t *testing.T) {
	originalLVMConfPath := lvmConfPath
	lvmConfPathTemp, err := os.CreateTemp("", "lvmconf")
	if err != nil {
		t.Fatal(err)
	}
	lvmConfPath = lvmConfPathTemp.Name()
	defer func() {
		os.Remove(lvmConfPath)
		lvmConfPath = originalLVMConfPath
	}()

	originalCephConfigDir := cephConfigDir
	cephConfigDir = t.TempDir()
	defer func() {
		cephConfigDir = originalCephConfigDir
	}()

	os.Setenv(oposd.OSDStoreTypeVarName, "bluestore")

	nodeName := "set1-data-0-rpf2k"
	mountedDev := "/mnt/" + nodeName
	mapperDev := "/dev/mapper/rook--vg-rook--lv1"
	clusterFSID := "4bfe8b72-5e69-4330-b6c0-4d914db8ab89"
	osdUUID := "c03d7353-96e5-4a41-98de-830dfff97d06"
	lvBlockPath := "/dev/rook-vg/rook-lv1"

	// Test case for creating new raw mode OSD on LV-backed PVC
	{
		t.Log("Test case for creating new raw mode OSD on LV-backed PVC")
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithOutput] %s %v", command, args)
			if command == "lsblk" && args[0] == mountedDev {
				return `SIZE="17179869184" ROTA="1" RO="0" TYPE="lvm" PKNAME="" NAME="/mnt/set1-data-0-rpf2k" KNAME="/dev/dm-1, a ...interface{})`, nil
			}
			if command == "sgdisk" {
				return "Disk identifier (GUID): 18484D7E-5287-4CE9-AC73-D02FB69055CE", nil
			}
			if slices.Contains(args, "lvm") && slices.Contains(args, "list") {
				return `{}`, nil
			}
			if args[0] == "auth" && args[1] == "get-or-create-key" {
				return "{\"key\":\"mysecurekey\"}", nil
			}
			if slices.Contains(args, "raw") && slices.Contains(args, "list") {
				return fmt.Sprintf(`{
				"0": {
					"ceph_fsid": "%s",
					"device": "%s",
					"osd_id": 0,
					"osd_uuid": "%s",
					"type": "bluestore"
				}
			}
			`, clusterFSID, mountedDev, osdUUID), nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithCombinedOutput] %s %v", command, args)
			if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" && args[8] == "/mnt/set1-data-0-rpf2k" {
				return "", nil
			}
			if slices.Contains(args, "lvm") && slices.Contains(args, "list") {
				return `{}`, nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}

		clusterInfo := &cephclient.ClusterInfo{
			CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 0},
			FSID:        clusterFSID,
			Context:     t.Context(),
		}
		context := &clusterd.Context{Executor: executor, ConfigDir: cephConfigDir}
		agent := &OsdAgent{clusterInfo: clusterInfo, nodeName: nodeName, pvcBacked: true, storeConfig: config.StoreConfig{DeviceClass: "myds", StoreType: "bluestore"}}
		devices := createPVCAvailableDevices()
		deviceOSDs, err := agent.configureCVDevices(context, devices)
		assert.Nil(t, err)
		assert.Len(t, deviceOSDs, 1)
		deviceOSD := deviceOSDs[0]
		logger.Infof("deviceOSDs: %+v", deviceOSDs)
		assert.Equal(t, osdUUID, deviceOSD.UUID)
		assert.Equal(t, mountedDev, deviceOSD.BlockPath)
		assert.Equal(t, true, deviceOSD.SkipLVRelease)
		assert.Equal(t, true, deviceOSD.LVBackedPV)
		assert.Equal(t, "raw", deviceOSD.CVMode)
		assert.Equal(t, "bluestore", deviceOSD.Store)
	}

	{
		// Test case for no available lvm mode OSD and existing raw mode OSD on LV-backed PVC, it should return info of raw mode OSD
		t.Log("Test case for with no available lvm mode OSD and existing raw mode OSD on LV-backed PVC, it should return info of raw mode OSD")
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithOutput] %s %v", command, args)
			if command == "lsblk" && args[0] == mountedDev {
				return fmt.Sprintf(`SIZE="17179869184" ROTA="1" RO="0" TYPE="lvm" PKNAME="" NAME="%s" KNAME="/dev/dm-1, a ...interface{})`, mapperDev), nil
			}
			if command == "sgdisk" {
				return "Disk identifier (GUID): 18484D7E-5287-4CE9-AC73-D02FB69055CE", nil
			}
			if args[1] == "ceph-volume" && args[4] == "lvm" && args[5] == "list" {
				return `{}`, nil
			}
			if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "list" && args[6] == mountedDev {
				return fmt.Sprintf(`{
				"0": {
					"ceph_fsid": "%s",
					"device": "%s",
					"osd_id": 0,
					"osd_uuid": "%s",
					"type": "bluestore"
				}
			}
			`, clusterFSID, mountedDev, osdUUID), nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
			return "", errors.Errorf("unknown command %s %s", command, args)
		}

		context := &clusterd.Context{Executor: executor, ConfigDir: cephConfigDir}
		clusterInfo := &cephclient.ClusterInfo{
			CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 0}, // It supports raw mode OSD
			FSID:        clusterFSID,
		}
		agent := &OsdAgent{clusterInfo: clusterInfo, nodeName: nodeName, pvcBacked: true, storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		devices := &DeviceOsdMapping{Entries: map[string]*DeviceOsdIDEntry{}}

		deviceOSDs, err := agent.configureCVDevices(context, devices)

		assert.Nil(t, err)
		assert.Len(t, deviceOSDs, 1)
		deviceOSD := deviceOSDs[0]
		logger.Infof("deviceOSDs: %+v", deviceOSDs)
		assert.Equal(t, osdUUID, deviceOSD.UUID)
		assert.Equal(t, mountedDev, deviceOSD.BlockPath)
		assert.Equal(t, true, deviceOSD.SkipLVRelease)
		assert.Equal(t, true, deviceOSD.LVBackedPV)
		assert.Equal(t, "raw", deviceOSD.CVMode)
		assert.Equal(t, "bluestore", deviceOSD.Store)
	}

	{
		// Test case for a lvm mode OSD on LV-backed PVC, it should return info of lvm mode OSD
		t.Log("Test case for a lvm mode OSD on LV-backed PVC, it should return info of lvm mode OSD")
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithOutput] %s %v", command, args)
			if command == "lsblk" && args[0] == mountedDev {
				return fmt.Sprintf(`SIZE="17179869184" ROTA="1" RO="0" TYPE="lvm" PKNAME="" NAME="%s" KNAME="/dev/dm-1"
	`, mapperDev), nil
			}
			if args[1] == "ceph-volume" && args[4] == "lvm" && args[5] == "list" {
				return fmt.Sprintf(`{
					"0": [
						{
							"devices": [
								"/dev/sdb"
							],
							"lv_name": "lv1",
							"lv_path": "%[1]s",
							"lv_size": "6.00g",
							"lv_tags": "ceph.block_device=%[1]s,ceph.block_uuid=hO8Hua-3H6B-qEt0-0NNN-ykFF-lsos-rSlmt2,ceph.cephx_lockbox_secret=,ceph.cluster_fsid=%[2]s,ceph.cluster_name=ceph,ceph.crush_device_class=None,ceph.encrypted=0,ceph.osd_fsid=%[3]s,ceph.osd_id=0,ceph.osdspec_affinity=,ceph.type=block,ceph.vdo=0",
							"lv_uuid": "hO8Hua-3H6B-qEt0-0NNN-ykFF-lsos-rSlmt2",
							"name": "lv1",
							"path": "%[1]s",
							"tags": {
								"ceph.block_device": "%[1]s",
								"ceph.block_uuid": "hO8Hua-3H6B-qEt0-0NNN-ykFF-lsos-rSlmt2",
								"ceph.cephx_lockbox_secret": "",
								"ceph.cluster_fsid": "%[2]s",
								"ceph.cluster_name": "ceph",
								"ceph.crush_device_class": "None",
								"ceph.encrypted": "0",
								"ceph.osd_fsid": "%[3]s",
								"ceph.osd_id": "0",
								"ceph.osdspec_affinity": "",
								"ceph.type": "block",
								"ceph.vdo": "0"
							},
							"type": "block",
							"vg_name": "test-vg"
						}
					]
				}
				`, lvBlockPath, clusterFSID, osdUUID), nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}

		context := &clusterd.Context{Executor: executor, ConfigDir: cephConfigDir}
		clusterInfo := &cephclient.ClusterInfo{
			CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 0}, // It supports raw mode OSD
			FSID:        clusterFSID,
		}
		agent := &OsdAgent{clusterInfo: clusterInfo, nodeName: nodeName, pvcBacked: true, storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		devices := &DeviceOsdMapping{Entries: map[string]*DeviceOsdIDEntry{}}

		deviceOSDs, err := agent.configureCVDevices(context, devices)

		assert.Nil(t, err)
		assert.Len(t, deviceOSDs, 1)
		deviceOSD := deviceOSDs[0]
		logger.Infof("deviceOSDs: %+v", deviceOSDs)
		assert.Equal(t, osdUUID, deviceOSD.UUID)
		assert.Equal(t, lvBlockPath, deviceOSD.BlockPath)
		assert.Equal(t, true, deviceOSD.SkipLVRelease)
		assert.Equal(t, true, deviceOSD.LVBackedPV)
		assert.Equal(t, "lvm", deviceOSD.CVMode)
		assert.Equal(t, "bluestore", deviceOSD.Store)
	}

	{
		t.Log("Test case for raw mode on partition")
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithOutput] %s %v", command, args)
			// get lsblk for disks from cephVolumeRAWTestResult var
			if command == "lsblk" && (args[0] == "/dev/vdb1") {
				return fmt.Sprintf(`SIZE="17179869184" ROTA="1" RO="0" TYPE="part" PKNAME="" NAME="%s" KNAME="%s"`, args[0], args[0]), nil
			}
			if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "list" {
				return cephVolumeRawPartitionTestResult, nil
			}
			if args[1] == "ceph-volume" && args[4] == "lvm" && args[5] == "list" {
				return `{}`, nil
			}
			if command == "sgdisk" {
				return "Disk identifier (GUID): 18484D7E-5287-4CE9-AC73-D02FB69055CE", nil
			}
			if args[0] == "osd" && args[1] == "tree" {
				return `{"nodes":[],"stray":[]}`, nil
			}
			if args[0] == "auth" && args[1] == "get-or-create-key" {
				return "{\"key\":\"mysecurekey\"}", nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		deviceClassSet := false
		executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithCombinedOutput] %s %v", command, args)
			if args[1] == "ceph-volume" && args[2] == "--log-path" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" && args[9] == "--crush-device-class" {
				assert.Equal(t, "myclass", args[10])
				deviceClassSet = true
				return "", nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		clusterInfo := &cephclient.ClusterInfo{
			FSID:    clusterFSID,
			Context: t.Context(),
		}
		context := &clusterd.Context{Executor: executor, ConfigDir: cephConfigDir}
		agent := &OsdAgent{clusterInfo: clusterInfo, nodeName: nodeName, storeConfig: config.StoreConfig{DeviceClass: "myclass", StoreType: "bluestore"}}
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"vdb1": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/vdb1"}, DeviceInfo: &sys.LocalDisk{Type: sys.PartType}},
			},
		}
		deviceOSDs, err := agent.configureCVDevices(context, devices)
		assert.Nil(t, err)
		assert.True(t, deviceClassSet)
		assert.Len(t, deviceOSDs, 1)
	}

	{
		// Test case for a raw mode OSD
		t.Log("Test case for a raw mode OSD")
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithOutput] %s %v", command, args)
			// get lsblk for disks from cephVolumeRAWTestResult var
			if command == "lsblk" && (args[0] == "/dev/vdb" || args[0] == "/dev/vdc") {
				return fmt.Sprintf(`SIZE="17179869184" ROTA="1" RO="0" TYPE="disk" PKNAME="" NAME="%s" KNAME="%s"`, args[0], args[0]), nil
			}
			if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "list" {
				return cephVolumeRAWTestResult, nil
			}
			if args[1] == "ceph-volume" && args[4] == "lvm" && args[5] == "list" {
				return `{}`, nil
			}
			if command == "sgdisk" {
				return "Disk identifier (GUID): 18484D7E-5287-4CE9-AC73-D02FB69055CE", nil
			}
			if args[0] == "auth" && args[1] == "get-or-create-key" {
				return "{\"key\":\"mysecurekey\"}", nil
			}
			if args[1] == "ceph-volume" && args[2] == "--log-path" && args[3] == sys.CephVolumeLogDir {
				return `{}`, nil
			}
			if args[0] == "osd" && args[1] == "tree" {
				return `{"nodes":[],"stray":[]}`, nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		deviceClassSet := false
		executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithCombinedOutput] %s %v", command, args)
			if args[1] == "ceph-volume" && args[2] == "--log-path" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" && args[9] == "--crush-device-class" {
				assert.Equal(t, "myclass", args[10])
				deviceClassSet = true
				return "", nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}

		clusterInfo := &cephclient.ClusterInfo{
			FSID:    clusterFSID,
			Context: t.Context(),
		}
		context := &clusterd.Context{Executor: executor, ConfigDir: cephConfigDir}
		agent := &OsdAgent{clusterInfo: clusterInfo, nodeName: nodeName, storeConfig: config.StoreConfig{DeviceClass: "myclass", StoreType: "bluestore"}}
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"vdb": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/vdb"}},
			},
		}
		_, err := agent.configureCVDevices(context, devices)
		assert.Nil(t, err)
		assert.True(t, deviceClassSet)
	}

	{
		// "ceph-volume raw list" without a device argument can miss freshly prepared OSDs.
		// The freshly prepared device must be listed individually and the OSD must be returned.
		t.Log("Test case for a raw mode OSD missing from the ceph-volume raw list results")
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithOutput] %s %v", command, args)
			if command == "lsblk" && (args[0] == "/dev/vdb1") {
				return fmt.Sprintf(`SIZE="17179869184" ROTA="1" RO="0" TYPE="part" PKNAME="" NAME="%s" KNAME="%s"`, args[0], args[0]), nil
			}
			if args[0] == "auth" && args[1] == "get-or-create-key" {
				return "{\"key\":\"mysecurekey\"}", nil
			}
			if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "list" && args[6] == "/dev/vdb1" {
				// listing the specific device finds the OSD
				return cephVolumeRawPartitionTestResult, nil
			}
			if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "list" {
				// listing all devices misses the freshly prepared OSD
				return `{}`, nil
			}
			if args[1] == "ceph-volume" && args[4] == "lvm" && args[5] == "list" {
				return `{}`, nil
			}
			if args[0] == "osd" && args[1] == "tree" {
				return `{"nodes":[],"stray":[]}`, nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithCombinedOutput] %s %v", command, args)
			if args[1] == "ceph-volume" && args[2] == "--log-path" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" {
				return "", nil
			}
			if command == "cryptsetup" && args[0] == "luksDump" {
				return "", errors.Errorf("%s is not a valid LUKS device", args[1])
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		clusterInfo := &cephclient.ClusterInfo{
			FSID:    clusterFSID,
			Context: context.TODO(),
		}
		context := &clusterd.Context{Executor: executor, ConfigDir: cephConfigDir}
		agent := &OsdAgent{clusterInfo: clusterInfo, nodeName: nodeName, storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"vdb1": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/vdb1"}, DeviceInfo: &sys.LocalDisk{Type: sys.PartType}},
			},
		}
		deviceOSDs, err := agent.configureCVDevices(context, devices)
		require.NoError(t, err)
		require.Len(t, deviceOSDs, 1)
		assert.Equal(t, "/dev/vdb1", deviceOSDs[0].BlockPath)
	}

	{
		// If a freshly prepared device cannot be listed even individually, the prepare job
		// must fail instead of silently reporting fewer OSDs than were prepared.
		t.Log("Test case for a raw mode OSD missing from all ceph-volume raw list results")
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithOutput] %s %v", command, args)
			if args[0] == "auth" && args[1] == "get-or-create-key" {
				return "{\"key\":\"mysecurekey\"}", nil
			}
			if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "list" {
				return `{}`, nil
			}
			if args[1] == "ceph-volume" && args[4] == "lvm" && args[5] == "list" {
				return `{}`, nil
			}
			if args[0] == "osd" && args[1] == "tree" {
				return `{"nodes":[],"stray":[]}`, nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
			logger.Infof("[MockExecuteCommandWithCombinedOutput] %s %v", command, args)
			if args[1] == "ceph-volume" && args[2] == "--log-path" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" {
				return "", nil
			}
			if command == "cryptsetup" && args[0] == "luksDump" {
				return "", errors.Errorf("%s is not a valid LUKS device", args[1])
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		clusterInfo := &cephclient.ClusterInfo{
			FSID:    clusterFSID,
			Context: context.TODO(),
		}
		context := &clusterd.Context{Executor: executor, ConfigDir: cephConfigDir}
		agent := &OsdAgent{clusterInfo: clusterInfo, nodeName: nodeName, storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"vdb1": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/vdb1"}, DeviceInfo: &sys.LocalDisk{Type: sys.PartType}},
			},
		}
		_, err := agent.configureCVDevices(context, devices)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ceph-volume does not report it")

		// encryptedDevice set at storage or node level must not skip the check on host OSDs
		isEncrypted = true
		defer func() { isEncrypted = false }()
		devices.Entries["vdb1"].Data = -1
		_, err = agent.configureCVDevices(context, devices)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ceph-volume does not report it")
	}
}

func testBaseArgs(args []string) error {
	// stdbuf -oL ceph-volume --log-path /tmp/ceph-log lvm batch --prepare --bluestore --yes --osds-per-device 1 --crush-device-class hdd /dev/sda --db-devices /dev/sdl1 --report
	if args[1] == "ceph-volume" && args[2] == "--log-path" && args[3] == sys.CephVolumeLogDir && args[4] == "lvm" && args[5] == "batch" && args[6] == "--prepare" && args[7] == "--bluestore" && args[8] == "--yes" {
		return nil
	}

	return errors.Errorf("unknown args %s ", args)
}

func testBasePrepareArgs(args []string) error {
	// stdbuf -oL ceph-volume --log-path /tmp/ceph-log lvm prepare --bluestore --crush-device-class hdd --data /dev/sda --block.db /dev/sdj1
	if args[1] == "ceph-volume" && args[2] == "--log-path" && args[3] == sys.CephVolumeLogDir && args[4] == "lvm" && args[5] == "prepare" && args[6] == "--bluestore" {
		return nil
	}

	return errors.Errorf("unknown args %s ", args)
}

func TestInitializeBlock(t *testing.T) {
	os.Setenv(oposd.OSDStoreTypeVarName, "bluestore")
	// Common vars for all the tests
	devices := &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
		},
	}

	// Test default behavior
	{
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" {
				return nil
			}

			// Second command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--report" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{Executor: executor}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed default behavior test")
		logger.Info("success, go to next test")
	}

	// Test encryption behavior
	{
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// First command
			if args[9] == "--dmcrypt" && args[10] == "--osds-per-device" && args[11] == "1" && args[12] == "/dev/sda" {
				return nil
			}

			// Second command
			if args[9] == "--dmcrypt" && args[10] == "--osds-per-device" && args[11] == "1" && args[12] == "/dev/sda" && args[13] == "--report" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{EncryptedDevice: true, StoreType: "bluestore"}}
		context := &clusterd.Context{Executor: executor}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed encryption test")
		logger.Info("success, go to next test")
	}

	// Test per-device encryption behavior
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", EncryptedDevice: true}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		for _, globalEncryption := range []bool{false, true} {
			executor := &exectest.MockExecutor{}
			executor.MockExecuteCommand = func(command string, args ...string) error {
				logger.Infof("%s %v", command, args)

				// Validate base common args
				err := testBaseArgs(args)
				if err != nil {
					return err
				}

				dmcryptCount := 0
				for _, arg := range args {
					if arg == "--dmcrypt" {
						dmcryptCount++
					}
				}
				if dmcryptCount != 1 {
					return errors.Errorf("expected --dmcrypt once, got %d: %s %s", dmcryptCount, command, args)
				}

				if slices.Contains(args, "--osds-per-device") && slices.Contains(args, "/dev/sda") {
					return nil
				}

				return errors.Errorf("unknown command %s %s", command, args)
			}
			a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{EncryptedDevice: globalEncryption, StoreType: "bluestore"}}
			context := &clusterd.Context{Executor: executor}

			forwardCombinedOutput(executor)
			err := a.initializeDevicesLVMMode(context, devices)
			assert.NoError(t, err, "failed per-device encryption test, global encryption %t", globalEncryption)
		}
		logger.Info("success, go to next test")
	}

	// Test per-device encryption with metadata device
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "sdb", EncryptedDevice: true}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == "/dev/sdb" && args[14] == "--dmcrypt" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return "", err
			}

			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == "/dev/sdb" && args[14] == "--dmcrypt" {
				return `[{"data": "/dev/sdb"}]`, nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{Name: "sda"}, {Name: "sdb"},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed per-device encryption with metadata device test")
		logger.Info("success, go to next test")
	}

	// Test two devices sharing a metadata device with different per-device encryption
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "sdb", EncryptedDevice: true}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
				"sdc": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sdc", MetadataDevice: "sdb"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{Name: "sda"}, {Name: "sdb"}, {Name: "sdc"},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.ErrorContains(t, err, "has more than 1 encryptedDevice value set")
		logger.Info("success, go to next test")
	}

	// Test per-device encryption with metadata partition device
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "sdb1", EncryptedDevice: true}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBasePrepareArgs(args)
			if err != nil {
				return err
			}

			if len(args) == 12 && args[7] == "--data" && args[8] == "/dev/sda" && args[9] == "--block.db" && args[10] == "/dev/sdb1" && args[11] == "--dmcrypt" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{Name: "sda"}, {Name: "sdb1", Type: sys.PartType},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed per-device encryption with metadata partition device test")
		logger.Info("success, go to next test")
	}

	// Test multiple OSD per device
	{
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "3" && args[11] == "/dev/sda" {
				return nil
			}

			// Second command
			if args[9] == "--osds-per-device" && args[10] == "3" && args[11] == "/dev/sda" && args[12] == "--report" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{OSDsPerDevice: 3, StoreType: "bluestore"}}
		context := &clusterd.Context{Executor: executor}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed multiple osd test")
		logger.Info("success, go to next test")
	}

	// Test crush device class
	{
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--crush-device-class" && args[13] == "hybrid" {
				return nil
			}

			// Second command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--crush-device-class" && args[13] == "hybrid" && args[14] == "--report" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{DeviceClass: "hybrid", StoreType: "bluestore"}}
		context := &clusterd.Context{Executor: executor}
		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed crush device class test")
		logger.Info("success, go to next test")
	}

	// Test with metadata device and one osd per device
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "sdb"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == "/dev/sdb" {
				return nil
			}

			// Second command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == "/dev/sdb" && args[14] == "--report" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return "", err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == "/dev/sdb" {
				return `[{"data": "/dev/sdb"}]`, nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{Name: "sda"}, {Name: "sdb"},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		if err != nil {
			assert.NoError(t, err, "failed metadata test")
		} else {
			logger.Info("success, go to next test")
		}
	}

	// Test with metadata device and multiple osds per device
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", OSDsPerDevice: 2, MetadataDevice: "sdb"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "2" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == "/dev/sdb" {
				return nil
			}

			// Second command
			if args[9] == "--osds-per-device" && args[10] == "2" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == "/dev/sdb" && args[14] == "--report" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return "", err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "2" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == "/dev/sdb" {
				return fmt.Sprintf(`[{"block_db": "%s", "data": "%s"}, {"block_db": "%s", "data": "%s"}]`, "/dev/sdb", "/dev/sda", "/dev/sdb", "/dev/sda"), nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{Name: "sda"}, {Name: "sdb"},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		if err != nil {
			assert.NoError(t, err, "failed metadata test")
		} else {
			logger.Info("success, go to next test")
		}
	}

	// Test with metadata partition devices specified in the global OSD configuration or in the node level OSD configuration
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
				"sdc": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sdc"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}, metadataDevice: "/dev/sdb1"}
		context := &clusterd.Context{
			Devices: []*sys.LocalDisk{
				{Name: "sda"},
				{Name: "sdc"},
				{Name: "sdb1", Type: sys.PartType},
			},
		}

		err := a.initializeDevicesLVMMode(context, devices)
		logger.Warning(err)
		assert.ErrorContains(t, err, "can not be specified as metadataDevice in the global OSD configuration or in the node level OSD configuration")
	}

	// Test with two devices specifies the same partition, and multiple OSDs per device
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "sdb1"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
				"sdc": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sdc", MetadataDevice: "sdb1"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBasePrepareArgs(args)
			if err != nil {
				return err
			}

			if args[7] == "--data" && args[8] == "/dev/sda" && args[9] == "--block.db" && args[10] == "/dev/sdb1" {
				return nil
			}
			if args[7] == "--data" && args[8] == "/dev/sdc" && args[9] == "--block.db" && args[10] == "/dev/sdb1" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{OSDsPerDevice: 3, StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{Name: "sda"},
				{Name: "sdc"},
				{Name: "sdb1", Type: sys.PartType},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		if err != nil {
			assert.NoError(t, err, "failed metadata test")
		} else {
			logger.Info("success, go to next test")
		}
	}

	// Test with metadata partition devices
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "sdb1"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBasePrepareArgs(args)
			if err != nil {
				return err
			}

			if args[7] == "--data" && args[8] == "/dev/sda" && args[9] == "--block.db" && args[10] == "/dev/sdb1" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{Name: "sda"}, {Name: "sdb1", Type: sys.PartType},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		if err != nil {
			assert.NoError(t, err, "failed metadata test")
		} else {
			logger.Info("success, go to next test")
		}
	}

	// Test with two metadata devices, one is lvm, one is partition — both use lvm prepare
	{
		metadataDevicePath := "/dev/test-rook-vg/test-rook-lv"
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "sdb1"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
				"sdc": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sdc", MetadataDevice: metadataDevicePath}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{
			MockExecuteCommand: func(command string, args ...string) error {
				logger.Infof("%s %v", command, args)

				err := testBasePrepareArgs(args)
				if err != nil {
					return err
				}

				// partition metadata device
				if args[7] == "--data" && args[8] == "/dev/sda" && args[9] == "--block.db" && args[10] == "/dev/sdb1" {
					return nil
				}

				// lvm metadata device
				if args[7] == "--data" && args[8] == "/dev/sdc" && args[9] == "--block.db" && args[10] == metadataDevicePath {
					return nil
				}

				return errors.Errorf("unknown command %s %s", command, args)
			},
		}

		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{Name: "sda"},
				{Name: "sdb1", Type: sys.PartType},
				{
					Name:     "sdc",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name:     "vg-test-rook-lv",
					Type:     "lvm",
					DevLinks: "/dev/mapper/test--rook--vg-test--rook--lv /dev/test-rook-vg/test-rook-lv",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		if err != nil {
			assert.NoError(t, err, "failed metadata test")
		} else {
			logger.Info("success, go to next test")
		}
	}

	// Test with metadata devices with dev by-id
	{
		metadataDeviceByIDPath := "/dev/disk/by-id/nvme-Samsung_SSD_970_EVO_Plus_1TB_XXX"
		metadataDevicePath := "/dev/nvme0n1"
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: metadataDeviceByIDPath}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == metadataDevicePath {
				return nil
			}

			// Second command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == metadataDevicePath && args[14] == "--report" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return "", err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == metadataDevicePath {
				return fmt.Sprintf(`[{"block_db": "%s", "data": "%s"}]`, metadataDevicePath, "/dev/sda"), nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{
					Name:     "sda",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name:     "nvme0n1",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/nvme-Samsung_SSD_970_EVO_Plus_1TB_XXX /dev/disk/by-path/pci-0000:d8:00.0-nvme-1",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		if err != nil {
			assert.NoError(t, err, "failed metadata device by-id test")
		} else {
			logger.Info("success, go to next test")
		}
	}

	// Test with metadata partition devices with dev by-id
	{
		metadataDeviceByIDPath := "/dev/disk/by-id/nvme-BC511_NVMe_SK_hynix_512GB_CD08N413611008838-part1"
		metadataDevicePath := "/dev/nvme0n1p1"
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: metadataDeviceByIDPath}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBasePrepareArgs(args)
			if err != nil {
				return err
			}

			if args[7] == "--data" && args[8] == "/dev/sda" && args[9] == "--block.db" && args[10] == metadataDevicePath {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{
					Name:     "sda",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name:     "nvme0n1p1",
					Type:     "part",
					DevLinks: "/dev/disk/by-id/nvme-BC511_NVMe_SK_hynix_512GB_CD08N413611008838-part1 /dev/disk/by-partuuid/7cf003d3-3a56-4011-b736-b5a741b0aabc",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		if err != nil {
			assert.NoError(t, err, "failed metadata partition device by-id test")
		} else {
			logger.Info("success, go to next test")
		}
	}

	// Test with metadata devices with dev by-path
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {
					Data:     -1,
					Metadata: nil,
					Config: DesiredDevice{
						Name:           "/dev/sda",
						MetadataDevice: "/dev/disk/by-path/pci-0000:d8:00.0-nvme-1",
					},
					DeviceInfo: &sys.LocalDisk{Type: sys.DiskType},
				},
			},
		}
		metadataDevicePath := "/dev/nvme0n1"

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == metadataDevicePath {
				return nil
			}

			// Second command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == metadataDevicePath && args[14] == "--report" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return "", err
			}

			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == metadataDevicePath {
				return fmt.Sprintf(`[{"block_db": "%s", "data": "%s"}]`, metadataDevicePath, "/dev/sda"), nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		agent := &OsdAgent{
			clusterInfo: &cephclient.ClusterInfo{
				CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0},
			},
			nodeName:    "node1",
			storeConfig: config.StoreConfig{StoreType: "bluestore"},
		}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{
					Name:     "sda",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name:     "nvme0n1",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/nvme-WUS4CB016D7P3E3_A069B634 /dev/disk/by-path/pci-0000:d8:00.0-nvme-1",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := agent.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed metadata device by-path test")
		logger.Info("success, go to next test")
	}

	// Test with metadata partition devices with dev by-path
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {
					Data:     -1,
					Metadata: nil,
					Config: DesiredDevice{
						Name:           "/dev/sda",
						MetadataDevice: "/dev/disk/by-path/pci-0000:3a:00.0-nvme-1-part1",
					},
					DeviceInfo: &sys.LocalDisk{Type: sys.DiskType},
				},
			},
		}
		metadataDevicePath := "/dev/nvme0n1p1"

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBasePrepareArgs(args)
			if err != nil {
				return err
			}

			if args[7] == "--data" && args[8] == "/dev/sda" && args[9] == "--block.db" && args[10] == metadataDevicePath {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}

		agent := &OsdAgent{
			clusterInfo: &cephclient.ClusterInfo{
				CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0},
			},
			nodeName:    "node1",
			storeConfig: config.StoreConfig{StoreType: "bluestore"},
		}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{
					Name:     "sda",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name:     "nvme0n1p1",
					Type:     "part",
					DevLinks: "/dev/disk/by-path/pci-0000:3a:00.0-nvme-1-part1 /dev/disk/by-id/nvme-BC511_NVMe_SK_hynix_512GB_CD08N413611008838-part1 /dev/disk/by-partuuid/7cf003d3-3a56-4011-b736-b5a741b0aabc",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := agent.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed metadata device by-path test")
		logger.Info("success, go to next test")
	}

	// Test with metadata devices with lvm — should use lvm prepare
	{
		metadataDevicePath := "/dev/test-rook-vg/test-rook-lv"
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {
					Data:     -1,
					Metadata: nil,
					Config: DesiredDevice{
						Name:           "/dev/sda",
						MetadataDevice: metadataDevicePath,
					},
					DeviceInfo: &sys.LocalDisk{Type: sys.DiskType},
				},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			err := testBasePrepareArgs(args)
			if err != nil {
				return err
			}

			// lvm prepare with LV metadata device
			if args[7] == "--data" && args[8] == "/dev/sda" && args[9] == "--block.db" && args[10] == metadataDevicePath {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}
		agent := &OsdAgent{
			clusterInfo: &cephclient.ClusterInfo{
				CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0},
			},
			nodeName:    "node1",
			storeConfig: config.StoreConfig{StoreType: "bluestore"},
		}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{
					Name:     "sda",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name:     "vg-test-rook-lv",
					Type:     "lvm",
					DevLinks: "/dev/mapper/test--rook--vg-test--rook--lv /dev/test-rook-vg/test-rook-lv",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := agent.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed metadata device lvm test")
		logger.Info("success, go to next test")
	}

	// Test with metadata devices with dev by-path not found
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {
					Data:     -1,
					Metadata: nil,
					Config: DesiredDevice{
						Name:           "/dev/sda",
						MetadataDevice: "/dev/disk/by-path/pci-0000:d8:00.0-nvme-1",
					},
					DeviceInfo: &sys.LocalDisk{Type: sys.DiskType},
				},
			},
		}

		executor := &exectest.MockExecutor{}

		agent := &OsdAgent{
			clusterInfo: &cephclient.ClusterInfo{
				CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 0},
			},
			nodeName:    "node1",
			storeConfig: config.StoreConfig{StoreType: "bluestore"},
		}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{
					Name:     "sda",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name:     "nvme1n1",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/nvme-WUS4CB016D7P3E3_A069B634 /dev/disk/by-path/pci-0000:d8:00.0-nvme-xxxx",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := agent.initializeDevicesLVMMode(context, devices)
		assert.Error(t, err, "metadata device by-path is not found")
		logger.Info("success, go to next test")
	}
}

func TestInitializeBlockPVC(t *testing.T) {
	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" {
			return initializeBlockPVCTestResult, nil
		}

		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	// Test for argument raw  without flag --crush-device-class.
	context := &clusterd.Context{Executor: executor}
	clusterInfo := &cephclient.ClusterInfo{
		CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 0},
	}
	a := &OsdAgent{clusterInfo: clusterInfo, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
	devices := &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"data": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k"}},
		},
	}

	blockPath, metadataBlockPath, walBlockPath, err := a.initializeBlockPVC(context, devices, false)
	assert.Nil(t, err)
	assert.Equal(t, "/mnt/set1-data-0-rpf2k", blockPath)
	assert.Equal(t, "", metadataBlockPath)
	assert.Equal(t, "", walBlockPath)

	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" && args[9] == "--crush-device-class" {
			if len(args) > 9 {
				assert.Equal(t, "foo", args[10])
			} else {
				assert.Equal(t, "foo", args[8])
			}
			return initializeBlockPVCTestResult, nil
		}

		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	// node-level class via storeConfig (flag-bound to ROOK_OSD_CRUSH_DEVICE_CLASS)
	clusterInfo = &cephclient.ClusterInfo{
		CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 0},
	}
	a = &OsdAgent{clusterInfo: clusterInfo, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore", DeviceClass: "foo"}}
	devices = &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"data": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k"}},
		},
	}

	blockPath, metadataBlockPath, walBlockPath, err = a.initializeBlockPVC(context, devices, false)
	assert.Nil(t, err)
	assert.Equal(t, "/mnt/set1-data-0-rpf2k", blockPath)
	assert.Equal(t, "", metadataBlockPath)
	assert.Equal(t, "", walBlockPath)

	// per-device class overrides node-level
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" && args[9] == "--crush-device-class" {
			if len(args) > 9 {
				assert.Equal(t, "bar", args[10])
			} else {
				assert.Equal(t, "bar", args[8])
			}
			return initializeBlockPVCTestResult, nil
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	a = &OsdAgent{clusterInfo: clusterInfo, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore", DeviceClass: "foo"}}
	devices = &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"data": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k", DeviceClass: "bar"}},
		},
	}
	blockPath, metadataBlockPath, walBlockPath, err = a.initializeBlockPVC(context, devices, false)
	assert.Nil(t, err)
	assert.Equal(t, "/mnt/set1-data-0-rpf2k", blockPath)
	assert.Equal(t, "", metadataBlockPath)
	assert.Equal(t, "", walBlockPath)

	// Test for condition when Data !=-1 with flag --crush-device-class.
	devices = &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"data": {Data: 0, Metadata: nil, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k"}},
		},
	}

	blockPath, metadataBlockPath, walBlockPath, err = a.initializeBlockPVC(context, devices, false)
	assert.Nil(t, err)
	assert.Equal(t, "", blockPath)
	assert.Equal(t, "", metadataBlockPath)
	assert.Equal(t, "", walBlockPath)

	// Test for condition when osd is prepared with existing osd ID
	a = &OsdAgent{clusterInfo: clusterInfo, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore", DeviceClass: "foo"}, migrateOSD: &oposd.OSDInfo{ID: 3, BlockPath: "/dev/sda"}}
	devices = &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"data": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k"}, DeviceInfo: &sys.LocalDisk{RealPath: "/dev/sda"}},
		},
	}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" && args[9] == "--osd-id" && args[10] == "3" {
			return initializeBlockPVCTestResult, nil
		}

		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	blockPath, metadataBlockPath, walBlockPath, err = a.initializeBlockPVC(context, devices, false)
	assert.Nil(t, err)
	assert.Equal(t, "/mnt/set1-data-0-rpf2k", blockPath)
	assert.Equal(t, "", metadataBlockPath)
	assert.Equal(t, "", walBlockPath)

	// Test for condition that --osd-id is not passed for the devices that don't match the OSD to be migrated.
	a = &OsdAgent{clusterInfo: clusterInfo, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore", DeviceClass: "foo"}, migrateOSD: &oposd.OSDInfo{ID: 3, BlockPath: "/dev/sda"}}
	devices = &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"data": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k"}, DeviceInfo: &sys.LocalDisk{RealPath: "/dev/sdb"}},
		},
	}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" && args[9] != "--osd-id" && args[10] != "3" {
			return initializeBlockPVCTestResult, nil
		}

		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	blockPath, metadataBlockPath, walBlockPath, err = a.initializeBlockPVC(context, devices, false)
	assert.Nil(t, err)
	assert.Equal(t, "/mnt/set1-data-0-rpf2k", blockPath)
	assert.Equal(t, "", metadataBlockPath)
	assert.Equal(t, "", walBlockPath)
}

func TestInitializeBlockPVCWithMetadata(t *testing.T) {
	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" && args[9] == "--block.db" {
			return initializeBlockPVCTestResult, nil
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	// Test with flag --block.db and without --crush-device-class flag.
	context := &clusterd.Context{Executor: executor}
	clusterInfo := &cephclient.ClusterInfo{
		CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 0},
	}
	a := &OsdAgent{clusterInfo: clusterInfo, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}

	devices := &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"data":     {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k"}},
			"metadata": {Data: 0, Metadata: []int{1}, Config: DesiredDevice{Name: "/srv/set1-metadata-0-8c7kr"}},
			"wal":      {Data: 1, Metadata: []int{2}, Config: DesiredDevice{Name: ""}},
		},
	}

	blockPath, metadataBlockPath, walBlockPath, err := a.initializeBlockPVC(context, devices, false)
	assert.Nil(t, err)
	assert.Equal(t, "/mnt/set1-data-0-rpf2k", blockPath)
	assert.Equal(t, "/srv/set1-metadata-0-8c7kr", metadataBlockPath)
	assert.Equal(t, "", walBlockPath)

	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if args[1] == "ceph-volume" && args[4] == "raw" && args[5] == "prepare" && args[6] == "--bluestore" && args[9] == "--crush-device-class" && args[11] == "--block.db" {
			return initializeBlockPVCTestResult, nil
		}

		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	// Test with flag --block.db and --crush-device-class flag.
	context = &clusterd.Context{Executor: executor}
	clusterInfo = &cephclient.ClusterInfo{
		CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 0},
	}
	a = &OsdAgent{clusterInfo: clusterInfo, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore", DeviceClass: "foo"}}

	devices = &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"data":     {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k"}},
			"metadata": {Data: 0, Metadata: []int{1}, Config: DesiredDevice{Name: "/srv/set1-metadata-0-8c7kr"}},
			"wal":      {Data: 1, Metadata: []int{2}, Config: DesiredDevice{Name: ""}},
		},
	}

	blockPath, metadataBlockPath, walBlockPath, err = a.initializeBlockPVC(context, devices, false)
	assert.Nil(t, err)
	assert.Equal(t, "/mnt/set1-data-0-rpf2k", blockPath)
	assert.Equal(t, "/srv/set1-metadata-0-8c7kr", metadataBlockPath)
	assert.Equal(t, "", walBlockPath)
}

func TestParseCephVolumeLVMResult(t *testing.T) {
	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)

		logger.Infof("%s %v", command, args)
		if command == "stdbuf" {
			if args[4] == "lvm" && args[5] == "list" {
				return cephVolumeLVMTestResult, nil
			}
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	context := &clusterd.Context{Executor: executor}
	osds, err := GetCephVolumeLVMOSDs(context, &cephclient.ClusterInfo{Namespace: "name"}, "4bfe8b72-5e69-4330-b6c0-4d914db8ab89", "", false, false)
	assert.Nil(t, err)
	require.NotNil(t, osds)
	assert.Equal(t, 2, len(osds))
	for _, osd := range osds {
		assert.False(t, osd.Encrypted)
	}

	t.Run("encrypted tag sets Encrypted", func(t *testing.T) {
		encryptedResult := strings.ReplaceAll(cephVolumeLVMTestResult, `"ceph.encrypted": "0"`, `"ceph.encrypted": "1"`)
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			if command == "stdbuf" && args[4] == "lvm" && args[5] == "list" {
				return encryptedResult, nil
			}
			return "", errors.Errorf("unknown command %s %s", command, args)
		}

		osds, err := GetCephVolumeLVMOSDs(context, &cephclient.ClusterInfo{Namespace: "name"}, "4bfe8b72-5e69-4330-b6c0-4d914db8ab89", "", false, false)
		assert.Nil(t, err)
		require.Equal(t, 2, len(osds))
		for _, osd := range osds {
			assert.True(t, osd.Encrypted)
		}
	})
}

func TestCephVolumeResponseIsNotLoggedWithLockboxSecret(t *testing.T) {
	// the ceph-volume list output carries the cephx lockbox secret of every encrypted OSD, and the
	// OSD jobs pin their own log level to debug, so the raw response must never be logged as-is
	const lockboxValue = "AQBnE1Vp6hdNFhAAMMNHhxTLVwBWLcaHfnCNSg=="
	result := strings.ReplaceAll(cephVolumeLVMTestResult, "ceph.cephx_lockbox_secret=", "ceph.cephx_lockbox_secret="+lockboxValue)
	result = strings.ReplaceAll(result, `"ceph.cephx_lockbox_secret": ""`, `"ceph.cephx_lockbox_secret": "`+lockboxValue+`"`)

	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		if command == "stdbuf" {
			if args[4] == "lvm" && args[5] == "list" {
				return result, nil
			}
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	logBuf := bytes.NewBuffer([]byte{})
	capnslog.SetFormatter(capnslog.NewLogFormatter(logBuf, "", 0))
	capnslog.SetGlobalLogLevel(capnslog.DEBUG)

	context := &clusterd.Context{Executor: executor}
	osds, err := GetCephVolumeLVMOSDs(context, &cephclient.ClusterInfo{Namespace: "name"}, "4bfe8b72-5e69-4330-b6c0-4d914db8ab89", "", false, false)
	assert.NoError(t, err)
	require.Equal(t, 2, len(osds))

	logOutput := logBuf.String()
	assert.NotContains(t, logOutput, lockboxValue)
	// the rest of the response is still logged, since it is what makes the log line useful
	assert.Contains(t, logOutput, "dbe407e0-c1cb-495e-b30a-02e01de6c8ae")
}

func TestCephVolumeLVMResultParseFailureDoesNotLeakLockboxSecret(t *testing.T) {
	// ceph-volume list output carries ceph.cephx_lockbox_secret for encrypted OSDs.
	// This error becomes OrchestrationStatus.Message, which the OSD provisioning job
	// writes to a ConfigMap, so the payload must not ride along with it.
	const lockboxSecret = "EXAMPLELOCKBOXSECRET00000000000000000001"
	tags := `"tags": {"ceph.osd_fsid": "9ee6a1e7-1c3f-4c1e-9a5b-0c4b1f2d3e4f", "ceph.encrypted": "1", "ceph.cephx_lockbox_secret": "` + lockboxSecret + `"}`

	tests := []struct {
		name   string
		result string
		// the JSON value kind and Go type a type error reports; both empty when the
		// error is a syntax error, which reports only its own message
		jsonValue string
		goType    string
	}{
		{
			// path is a string in osdInfo, so a number is the shape a ceph-volume
			// schema change would take
			name:      "type error",
			result:    `{"0": [{"name": "osd-block-9ee6a1e7", "path": 12345, ` + tags + `, "type": "block"}]}`,
			jsonValue: "number",
			goType:    "string",
		},
		{
			// callCephVolume warns that stderr contamination breaks the unmarshal, so
			// a malformed response is the likelier failure here
			name:   "truncated response",
			result: `{"0": [{"name": "osd-block-9ee6a1e7", ` + tags,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			executor := &exectest.MockExecutor{}
			executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
				if command == "stdbuf" && args[4] == "lvm" && args[5] == "list" {
					return tc.result, nil
				}
				return "", errors.Errorf("unknown command %s %s", command, args)
			}

			context := &clusterd.Context{Executor: executor}
			_, err := GetCephVolumeLVMOSDs(context, &cephclient.ClusterInfo{Namespace: "name"}, "4bfe8b72-5e69-4330-b6c0-4d914db8ab89", "", false, false)

			require.Error(t, err)
			assert.NotContains(t, err.Error(), lockboxSecret)
			// the response size is the only context a syntax error leaves
			assert.Contains(t, err.Error(), fmt.Sprintf("(%d bytes)", len(tc.result)))
			if tc.jsonValue != "" {
				// match the structured error: the field path encoding/json renders
				// into the message is not a stable format
				var typeErr *json.UnmarshalTypeError
				require.ErrorAs(t, err, &typeErr)
				assert.Equal(t, tc.jsonValue, typeErr.Value)
				assert.Equal(t, tc.goType, typeErr.Type.String())
			}
		})
	}
}

// captureLogsAtLevel redirects the capnslog sink into a buffer at the given level for the duration
// of the test, restoring both the formatter and the package default level afterwards so later tests
// in this package keep logging to stderr instead of a buffer nobody reads.
func captureLogsAtLevel(t *testing.T, level capnslog.LogLevel) *bytes.Buffer {
	t.Helper()

	logBuf := bytes.NewBuffer([]byte{})
	capnslog.SetFormatter(capnslog.NewLogFormatter(logBuf, "", 0))
	capnslog.SetGlobalLogLevel(level)
	t.Cleanup(func() {
		capnslog.SetFormatter(capnslog.NewDefaultFormatter(os.Stderr))
		capnslog.SetGlobalLogLevel(capnslog.INFO)
	})

	return logBuf
}

// useCephVolumeLogDir moves the ceph-volume log directory into a temporary directory for the
// duration of the test and returns its path. The directory does not exist yet.
func useCephVolumeLogDir(t *testing.T) string {
	t.Helper()

	orig := sys.CephVolumeLogDir
	sys.CephVolumeLogDir = filepath.Join(t.TempDir(), "ceph-log")
	t.Cleanup(func() { sys.CephVolumeLogDir = orig })
	return sys.CephVolumeLogDir
}

func TestRedactCephVolumeOutputKeepsFollowingLines(t *testing.T) {
	// a negated character class matches a newline, so a secret that ends a line used to redact
	// everything up to the next comma or quote, which in line-oriented output is the whole
	// remainder of the log
	const lockboxSecret = "EXAMPLELOCKBOXSECRET00000000000000000003"
	output := "ceph.cephx_lockbox_secret=" + lockboxSecret + "\n" +
		"--> Zapping successful for: <Raw Device: /dev/vdb>\n"

	redacted := redactCephVolumeOutput(output)

	assert.NotContains(t, redacted, lockboxSecret)
	assert.Equal(t, "ceph.cephx_lockbox_secret=*****\n--> Zapping successful for: <Raw Device: /dev/vdb>\n", redacted)
}

// fakeCephxKey renders a key the way ceph-authtool --gen-print-key does: base64 of a little-endian
// key type, an 8-byte creation time, a little-endian secret length, and the secret
func fakeCephxKey(keyType, secretLen uint16, fill byte) string {
	raw := binary.LittleEndian.AppendUint16(nil, keyType)
	raw = append(raw, bytes.Repeat([]byte{fill}, 8)...)
	raw = binary.LittleEndian.AppendUint16(raw, secretLen)
	raw = append(raw, bytes.Repeat([]byte{fill}, int(secretLen))...)
	return base64.StdEncoding.EncodeToString(raw)
}

// cephVolumeLogWithSecrets is what ceph-volume v20 writes to its log while preparing an encrypted
// OSD: it logs every command it runs at INFO, so the lvchange that tags the block LV carries the
// lockbox secret and the ceph-authtool that writes the OSD keyring carries the OSD's cephx key
func cephVolumeLogWithSecrets(lockboxSecret, osdKey string) string {
	return "[2026-11-12 17:48:14,050][ceph_volume.process][INFO  ] Running command: /sbin/lvchange --addtag ceph.osd_id=1 --addtag ceph.cephx_lockbox_secret=" + lockboxSecret + " --addtag ceph.encrypted=1 /dev/ceph-2bd5a361/osd-block-04a967e3\n" +
		"[2026-11-12 17:48:25,431][ceph_volume.process][INFO  ] Running command: /usr/bin/ceph-authtool /var/lib/ceph/osd/ceph-1/keyring --create-keyring --name osd.1 --add-key " + osdKey + "\n"
}

func TestRedactCephVolumeOutputMasksCephxKeys(t *testing.T) {
	tests := []struct {
		name       string
		key        string
		wantPrefix string
		wantLen    int
	}{
		{name: "aes", key: fakeCephxKey(1, 16, 0x5a), wantPrefix: "AQ", wantLen: 40},
		{name: "aes-256", key: fakeCephxKey(2, 32, 0x5a), wantPrefix: "Ag", wantLen: 60},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.True(t, strings.HasPrefix(tc.key, tc.wantPrefix))
			require.Len(t, tc.key, tc.wantLen)
			output := "Running command: /usr/bin/ceph-authtool /var/lib/ceph/osd/ceph-1/keyring --create-keyring --name osd.1 --add-key " + tc.key + "\n" +
				"[osd.1]\n\tkey = " + tc.key + "\n"

			redacted := redactCephVolumeOutput(output)

			assert.Equal(t, "Running command: /usr/bin/ceph-authtool /var/lib/ceph/osd/ceph-1/keyring --create-keyring --name osd.1 --add-key *****\n"+
				"[osd.1]\n\tkey = *****\n", redacted)
		})
	}
}

func TestReadCVLogContentRedactsSecrets(t *testing.T) {
	// every caller prints the log it reads
	lockboxSecret := fakeCephxKey(2, 32, 0x11)
	osdKey := fakeCephxKey(2, 32, 0x22)
	logPath := filepath.Join(t.TempDir(), "ceph-volume.log")
	require.NoError(t, os.WriteFile(logPath, []byte(cephVolumeLogWithSecrets(lockboxSecret, osdKey)), 0o600))

	cvLog := readCVLogContent(logPath)

	assert.NotContains(t, cvLog, lockboxSecret)
	assert.NotContains(t, cvLog, osdKey)
	// only the secrets are masked: the tags after the lockbox secret survive
	assert.Contains(t, cvLog, "--addtag ceph.cephx_lockbox_secret=***** --addtag ceph.encrypted=1 /dev/ceph-2bd5a361/osd-block-04a967e3\n")
	assert.Contains(t, cvLog, "--name osd.1 --add-key *****\n")
}

func TestZapDeviceDoesNotLogLockboxSecret(t *testing.T) {
	// "ceph-volume lvm zap" reports the logical volume's lv_tags, which for an encrypted OSD carry
	// the dm-crypt lockbox secret. Both zap log lines are at WARNING and INFO, so they leak with no
	// debug logging enabled at all.
	const (
		lockboxSecret = "EXAMPLELOCKBOXSECRET00000000000000000002"
		devicePath    = "/dev/vdb"
	)
	// combined output, so ceph-volume's stderr is interleaved with the tags, and the second
	// occurrence ends a line rather than sitting between two commas
	zapOutput := `--> Zapping: /dev/ceph-5b0b1e3f/osd-block-9ee6a1e7
 stderr: lv_tags: ceph.block_device=/dev/ceph-5b0b1e3f/osd-block-9ee6a1e7,ceph.cephx_lockbox_secret=` + lockboxSecret + `,ceph.encrypted=1,ceph.osd_fsid=9ee6a1e7-1c3f-4c1e-9a5b-0c4b1f2d3e4f
Running command: /usr/bin/dd if=/dev/zero of=/dev/vdb bs=1M count=10 conv=fsync
 stderr: ceph.cephx_lockbox_secret=` + lockboxSecret + `
 stderr: 10+0 records in
--> Zapping successful for: <Raw Device: /dev/vdb>`

	tests := []struct {
		name string
		// ZapDevice tolerates a zap failure and continues with the direct cleanup, so both
		// branches log the output and both have to redact it
		zapErr error
		// the fragment that identifies the branch taken
		logMarker string
	}{
		{
			name:      "failure",
			zapErr:    errors.New("exit status 1"),
			logMarker: "ceph-volume lvm zap failed",
		},
		{
			name:      "success",
			logMarker: "ceph-volume lvm zap output",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logDir := useCephVolumeLogDir(t)
			var zapArgs []string
			executor := &exectest.MockExecutor{}
			executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
				if command == "stdbuf" && slices.Contains(args, "zap") {
					zapArgs = args
					return zapOutput, tc.zapErr
				}
				switch command {
				case "umount":
					return "not mounted", errors.New("not mounted")
				case "wipefs", "ceph-bluestore-tool", "dd":
					return "", nil
				}
				return "", errors.Errorf("unknown command %s %v", command, args)
			}

			logBuf := captureLogsAtLevel(t, capnslog.INFO)

			err := ZapDevice(&clusterd.Context{Executor: executor}, devicePath)
			require.NoError(t, err)

			assert.Equal(t, []string{"-oL", "ceph-volume", "--log-path", logDir, "lvm", "zap", devicePath}, zapArgs)
			logOutput := logBuf.String()
			require.Contains(t, logOutput, tc.logMarker)
			// the output is a string rendered with %s, so the literal form is the only
			// shape it can leak in
			assert.NotContains(t, logOutput, lockboxSecret)
			// the rest of the zap output is why the log line exists, and the redaction must
			// not take it along: the remainder of the tags line, the lines after the secret
			// that ends its own line, and the device being zapped
			assert.Contains(t, logOutput, "ceph.osd_fsid=9ee6a1e7-1c3f-4c1e-9a5b-0c4b1f2d3e4f")
			assert.Contains(t, logOutput, "stderr: 10+0 records in")
			assert.Contains(t, logOutput, "--> Zapping successful for: <Raw Device: /dev/vdb>")
			assert.Contains(t, logOutput, devicePath)
		})
	}
}

func TestParseCephVolumeRawResult(t *testing.T) {
	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if command == "stdbuf" {
			if args[4] == "raw" && args[5] == "list" {
				return cephVolumeRAWTestResult, nil
			}
		}

		// get lsblk for disks from cephVolumeRAWTestResult var
		if command == "lsblk" && (args[0] == "/dev/vdb" || args[0] == "/dev/vdc") {
			return fmt.Sprintf(`SIZE="17179869184" ROTA="1" RO="0" TYPE="disk" PKNAME="" NAME="%s" KNAME="%s"`, args[0], args[0]), nil
		}
		if command == "sgdisk" {
			return "Disk identifier (GUID): 18484D7E-5287-4CE9-AC73-D02FB69055CE", nil
		}
		return "", errors.Errorf("unknown command: %s, args: %#v", command, args)
	}
	clusterInfo := &cephclient.ClusterInfo{Namespace: "name"}

	context := &clusterd.Context{Executor: executor, Clientset: test.New(t, 3)}
	osds, err := GetCephVolumeRawOSDs(context, clusterInfo, "4bfe8b72-5e69-4330-b6c0-4d914db8ab89", "", "", "", false, false, nil)
	assert.Nil(t, err)
	require.NotNil(t, osds)
	assert.Equal(t, 2, len(osds))
}

func TestCephVolumeResultMultiClusterSingleOSD(t *testing.T) {
	executor := &exectest.MockExecutor{}
	// set up a mock function to return "rook owned" partitions on the device and it does not have a filesystem
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)

		if command == "stdbuf" {
			if args[4] == "lvm" && args[5] == "list" {
				return cephVolumeTestResultMultiCluster, nil
			}
		}

		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	context := &clusterd.Context{Executor: executor}
	osds, err := GetCephVolumeLVMOSDs(context, &cephclient.ClusterInfo{Namespace: "name"}, "451267e6-883f-4936-8dff-080d781c67d5", "", false, false)

	assert.Nil(t, err)
	require.NotNil(t, osds)
	assert.Equal(t, 1, len(osds))
	assert.Equal(t, osds[0].UUID, "dbe407e0-c1cb-495e-b30a-02e01de6c8ae")
}

func TestCephVolumeResultMultiClusterMultiOSD(t *testing.T) {
	executor := &exectest.MockExecutor{}
	// set up a mock function to return "rook owned" partitions on the device and it does not have a filesystem
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)

		if command == "stdbuf" {
			if args[4] == "lvm" && args[5] == "list" {
				return cephVolumeTestResultMultiClusterMultiOSD, nil
			}
		}

		return "", errors.Errorf("unknown command %s% s", command, args)
	}

	context := &clusterd.Context{Executor: executor}
	osds, err := GetCephVolumeLVMOSDs(context, &cephclient.ClusterInfo{Namespace: "name"}, "451267e6-883f-4936-8dff-080d781c67d5", "", false, false)
	assert.Nil(t, err)
	require.NotNil(t, osds)
	assert.Equal(t, 1, len(osds))
	assert.Equal(t, osds[0].UUID, "dbe407e0-c1cb-495e-b30a-02e01de6c8ae")
}

func TestSanitizeOSDsPerDevice(t *testing.T) {
	assert.Equal(t, "1", sanitizeOSDsPerDevice(-1))
	assert.Equal(t, "1", sanitizeOSDsPerDevice(0))
	assert.Equal(t, "1", sanitizeOSDsPerDevice(1))
	assert.Equal(t, "2", sanitizeOSDsPerDevice(2))
}

func TestGetDatabaseSize(t *testing.T) {
	assert.Equal(t, 0, getDatabaseSize(0, 0))
	assert.Equal(t, 2048, getDatabaseSize(4096, 2048))
}

func TestPrintCVLogContent(t *testing.T) {
	tmp, err := os.CreateTemp("", "cv-log")
	assert.Nil(t, err)

	defer os.Remove(tmp.Name())

	// Print c-v log, it is empty so this is simulating a failure (e,g: the file does not exist)
	cvLog := readCVLogContent(tmp.Name())
	assert.Empty(t, cvLog, cvLog)

	// Write content in the file
	cvDummyLog := []byte(`dummy log`)
	_, err = tmp.Write(cvDummyLog)
	assert.NoError(t, err)
	// Print again, now there is content
	cvLog = readCVLogContent(tmp.Name())
	assert.NotEmpty(t, cvLog, cvLog)
}

func TestGetEncryptedBlockPath(t *testing.T) {
	cvOp := `
2020-08-13 13:33:55.181541 D | exec: Running command: stdbuf -oL ceph-volume --log-path /var/log/ceph/set1-data-0-hfdc6 raw prepare --bluestore --data /dev/xvdce --crush-device-class hybriddu13 --dmcrypt --block.db /dev/xvdbb --block.wal /dev/xvdcu
2020-08-13 13:34:34.246638 I | cephosd: Running command: /usr/bin/ceph-authtool --gen-print-key
Running command: /usr/bin/ceph-authtool --gen-print-key
Running command: /usr/bin/ceph --cluster ceph --name client.bootstrap-osd --keyring /var/lib/ceph/bootstrap-osd/ceph.keyring -i - osd new e3c9ca4a-d00f-464b-9ac7-91fb151f6c8d
Running command: /usr/bin/ceph-authtool --gen-print-key
Running command: /usr/sbin/cryptsetup --batch-mode --key-file - luksFormat /dev/xvdce
Running command: /usr/sbin/cryptsetup --key-file - --allow-discards luksOpen /dev/xvdce ceph-e3c9ca4a-d00f-464b-9ac7-91fb151f6c8d-xvdce-block-dmcrypt
Running command: /usr/sbin/cryptsetup --batch-mode --key-file - luksFormat /dev/xvdcu
Running command: /usr/sbin/cryptsetup --key-file - --allow-discards luksOpen /dev/xvdcu ceph-e3c9ca4a-d00f-464b-9ac7-91fb151f6c8d-xvdcu-wal-dmcrypt
Running command: /usr/sbin/cryptsetup --batch-mode --key-file - luksFormat /dev/xvdbb
Running command: /usr/sbin/cryptsetup --key-file - --allow-discards luksOpen /dev/xvdbb ceph-e3c9ca4a-d00f-464b-9ac7-91fb151f6c8d-xvdbb-db-dmcrypt
Running command: /usr/bin/mount -t tmpfs tmpfs /var/lib/ceph/osd/ceph-2
Running command: /usr/bin/chown -R ceph:ceph /dev/mapper/ceph-e3c9ca4a-d00f-464b-9ac7-91fb151f6c8d-xvdce-block-dmcrypt
Running command: /usr/bin/ln -s /dev/mapper/ceph-e3c9ca4a-d00f-464b-9ac7-91fb151f6c8d-xvdce-block-dmcrypt /var/lib/ceph/osd/ceph-2/block
Running command: /usr/bin/ceph --cluster ceph --name client.bootstrap-osd --keyring /var/lib/ceph/bootstrap-osd/ceph.keyring mon getmap -o /var/lib/ceph/osd/ceph-2/activate.monmap`

	type args struct {
		op        string
		blockType string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{"not-found", args{"Running command: /usr/bin/mount -t tmpfs tmpfs /var/lib/ceph/osd/ceph-1", "block-dmcrypt"}, ""},
		{"found-block", args{cvOp, "block-dmcrypt"}, "/dev/mapper/ceph-e3c9ca4a-d00f-464b-9ac7-91fb151f6c8d-xvdce-block-dmcrypt"},
		{"found-db", args{cvOp, "db-dmcrypt"}, "/dev/mapper/ceph-e3c9ca4a-d00f-464b-9ac7-91fb151f6c8d-xvdbb-db-dmcrypt"},
		{"found-wal", args{cvOp, "wal-dmcrypt"}, "/dev/mapper/ceph-e3c9ca4a-d00f-464b-9ac7-91fb151f6c8d-xvdcu-wal-dmcrypt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getEncryptedBlockPath(tt.args.op, tt.args.blockType); got != tt.want {
				t.Errorf("getEncryptedBlockPath() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInitializeBlockWithMD(t *testing.T) {
	// Test default behavior
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "/dev/sdd"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}

		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// Second command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/sda" && args[12] == "--db-devices" && args[13] == "/dev/sdd" && args[14] == "--report" {
				return `[{"block_db": "/dev/sdd", "encryption": "None", "data": "/dev/sda", "data_size": "100.00 GB", "block_db_size": "100.00 GB"}]`, nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 15, Minor: 2, Extra: 10}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{
					Name:     "sda",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name:     "sdd",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/nvme-Samsung_SSD_970_EVO_Plus_1TB_XXX /dev/disk/by-path/pci-0000:d8:00.0-nvme-1",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed default behavior test")
	}

	// Test initialize with LV as metadata device — should use lvm prepare
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "vg0/lv0"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			},
		}
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			err := testBasePrepareArgs(args)
			if err != nil {
				return err
			}

			// lvm prepare with LV metadata device
			if args[7] == "--data" && args[8] == "/dev/sda" && args[9] == "--block.db" && args[10] == "/dev/vg0/lv0" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 4}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{
					Name:     "sda",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name: "vg0/lv0",
					Type: "lvm",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed LV as metadataDevice test")
	}
	// Test initialize multipath device with metadata devices
	{
		devices := &DeviceOsdMapping{
			Entries: map[string]*DeviceOsdIDEntry{
				"dm-0": {Data: -1, Metadata: nil, Config: DesiredDevice{Name: "/dev/dm-0", MetadataDevice: "/dev/sdd"}, DeviceInfo: &sys.LocalDisk{Type: sys.MultiPath, RealPath: "/dev/mapper/mpatha"}},
			},
		}
		executor := &exectest.MockExecutor{}
		executor.MockExecuteCommand = func(command string, args ...string) error {
			logger.Infof("%s %v", command, args)

			// Validate base common args
			err := testBaseArgs(args)
			if err != nil {
				return err
			}

			// Second command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/mapper/mpatha" && args[12] == "--db-devices" && args[13] == "/dev/sdd" {
				return nil
			}

			return errors.Errorf("unknown command %s %s", command, args)
		}
		executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
			// First command
			if args[9] == "--osds-per-device" && args[10] == "1" && args[11] == "/dev/mapper/mpatha" && args[12] == "--db-devices" && args[13] == "/dev/sdd" && args[14] == "--report" {
				return `[{"block_db": "/dev/sdd", "encryption": "None", "data": "/dev/mapper/mpatha", "data_size": "100.00 GB", "block_db_size": "10.00 GB"}]`, nil
			}

			return "", errors.Errorf("unknown command %s %s", command, args)
		}
		a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 17, Minor: 2, Extra: 4}}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
		context := &clusterd.Context{
			Executor: executor,
			Devices: []*sys.LocalDisk{
				{
					Name:     "sdd",
					Type:     "disk",
					DevLinks: "/dev/disk/by-id/wwn-0x6f4ee080051fd00029bb505f1df6ee3a /dev/disk/by-path/pci-0000:3b:00.0-scsi-0:2:0:0",
				},
				{
					Name:     "dm-0",
					Type:     "mpath",
					RealPath: "/dev/mapper/mpatha",
				},
			},
		}

		forwardCombinedOutput(executor)
		err := a.initializeDevicesLVMMode(context, devices)
		assert.NoError(t, err, "failed LV as metadataDevice test")
	}
}

func TestAllowRawMode(t *testing.T) {
	type fields struct {
		metadataDevice string
		storeConfig    config.StoreConfig
	}
	type args struct {
		context   *clusterd.Context
		pvcBacked bool
	}
	tests := []struct {
		name    string
		fields  fields
		args    args
		want    bool
		wantErr bool
	}{
		{"raw simple scenario supported", fields{"", config.StoreConfig{}}, args{&clusterd.Context{}, false}, true, false},
		{"lvm complex scenario not supported: encrypted", fields{"", config.StoreConfig{EncryptedDevice: true}}, args{&clusterd.Context{}, false}, false, false},
		{"lvm complex scenario not supported: osd per device > 1", fields{"", config.StoreConfig{OSDsPerDevice: 2}}, args{&clusterd.Context{}, false}, false, false},
		{"lvm complex scenario not supported: metadata dev", fields{"/dev/sdb", config.StoreConfig{}}, args{&clusterd.Context{}, false}, false, false},
		{"lvm complex scenario not supported: metadata dev", fields{"/dev/sdb", config.StoreConfig{}}, args{&clusterd.Context{}, false}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &OsdAgent{
				metadataDevice: tt.fields.metadataDevice,
				storeConfig:    tt.fields.storeConfig,
			}
			got, err := a.allowRawMode(tt.args.context)
			if (err != nil) != tt.wantErr {
				t.Errorf("OsdAgent.allowRawMode() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("OsdAgent.allowRawMode() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInitializeDevicesPerDeviceEncryption(t *testing.T) {
	// global encryption is off, so raw mode is allowed and only the per-device
	// setting can keep the encrypted device out of it
	var rawPrepared, lvmPrepared [][]string
	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if slices.Contains(args, "raw") && slices.Contains(args, "prepare") {
			rawPrepared = append(rawPrepared, args)
			return "", nil
		}
		if slices.Contains(args, "lvm") && slices.Contains(args, "batch") && !slices.Contains(args, "--report") {
			lvmPrepared = append(lvmPrepared, args)
			return "", nil
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	executor.MockExecuteCommand = func(command string, args ...string) error {
		logger.Infof("%s %v", command, args)
		if slices.Contains(args, "lvm") && slices.Contains(args, "batch") && slices.Contains(args, "--report") {
			return nil
		}
		return errors.Errorf("unknown command %s %s", command, args)
	}

	devices := &DeviceOsdMapping{
		Entries: map[string]*DeviceOsdIDEntry{
			"sda": {Data: -1, Config: DesiredDevice{Name: "sda", EncryptedDevice: true}, DeviceInfo: &sys.LocalDisk{Name: "sda", Type: sys.DiskType}},
			"sdc": {Data: -1, Config: DesiredDevice{Name: "sdc"}, DeviceInfo: &sys.LocalDisk{Name: "sdc", Type: sys.DiskType}},
		},
	}
	a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
	context := &clusterd.Context{Executor: executor}

	preparedRawDevices, err := a.initializeDevices(context, devices)
	assert.NoError(t, err)
	assert.Equal(t, []string{"/dev/sdc"}, preparedRawDevices)

	require.Len(t, rawPrepared, 1)
	assert.Contains(t, rawPrepared[0], "/dev/sdc")
	assert.NotContains(t, rawPrepared[0], "/dev/sda")
	assert.NotContains(t, rawPrepared[0], "--dmcrypt")

	require.Len(t, lvmPrepared, 1)
	assert.Contains(t, lvmPrepared[0], "/dev/sda")
	assert.NotContains(t, lvmPrepared[0], "/dev/sdc")
	assert.Contains(t, lvmPrepared[0], "--dmcrypt")
}

func TestAppendOSDInfo(t *testing.T) {
	// Set 1: duplicate entries
	{
		currentOSDs := []oposd.OSDInfo{
			{ID: 0, Cluster: "ceph", UUID: "275950b5-dcb3-4c3e-b0df-014b16755dc5", DevicePartUUID: "", BlockPath: "/dev/ceph-48b22180-8358-4ab4-aec0-3fb83a20328b/osd-block-275950b5-dcb3-4c3e-b0df-014b16755dc5", MetadataPath: "", WalPath: "", SkipLVRelease: false, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "lvm", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 1, Cluster: "ceph", UUID: "3206c1c0-7ea2-412b-bd42-708cfe5e4acb", DevicePartUUID: "", BlockPath: "/dev/ceph-140a1344-636d-4442-85b3-bb3cd18ca002/osd-block-3206c1c0-7ea2-412b-bd42-708cfe5e4acb", MetadataPath: "", WalPath: "", SkipLVRelease: false, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "lvm", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 2, Cluster: "ceph", UUID: "7ea5e98b-755c-4837-a2a3-9ad61e67cf6f", DevicePartUUID: "", BlockPath: "/dev/ceph-0c466524-57a3-4e5f-b4e3-04538ff0aced/osd-block-7ea5e98b-755c-4837-a2a3-9ad61e67cf6f", MetadataPath: "", WalPath: "", SkipLVRelease: false, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "lvm", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
		}
		newOSDs := []oposd.OSDInfo{
			{ID: 2, Cluster: "ceph", UUID: "7ea5e98b-755c-4837-a2a3-9ad61e67cf6f", DevicePartUUID: "", BlockPath: "/dev/mapper/ceph--0c466524--57a3--4e5f--b4e3--04538ff0aced-osd--block--7ea5e98b--755c--4837--a2a3--9ad61e67cf6f", MetadataPath: "", WalPath: "", SkipLVRelease: true, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "raw", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 0, Cluster: "ceph", UUID: "275950b5-dcb3-4c3e-b0df-014b16755dc5", DevicePartUUID: "", BlockPath: "/dev/mapper/ceph--48b22180--8358--4ab4--aec0--3fb83a20328b-osd--block--275950b5--dcb3--4c3e--b0df--014b16755dc5", MetadataPath: "", WalPath: "", SkipLVRelease: true, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "raw", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 1, Cluster: "ceph", UUID: "3206c1c0-7ea2-412b-bd42-708cfe5e4acb", DevicePartUUID: "", BlockPath: "/dev/mapper/ceph--140a1344--636d--4442--85b3--bb3cd18ca002-osd--block--3206c1c0--7ea2--412b--bd42--708cfe5e4acb", MetadataPath: "", WalPath: "", SkipLVRelease: true, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "raw", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
		}
		trimmedOSDs := appendOSDInfo(currentOSDs, newOSDs)
		assert.Equal(t, 3, len(trimmedOSDs))
		assert.NotContains(t, trimmedOSDs[0].BlockPath, "mapper")
	}

	// Set 2: no duplicate entries, just a mix of RAW and LVM OSDs should not trim anything
	{
		currentOSDs := []oposd.OSDInfo{
			{ID: 0, Cluster: "ceph", UUID: "275950b5-dcb3-4c3e-b0df-014b16755dc5", DevicePartUUID: "", BlockPath: "/dev/ceph-48b22180-8358-4ab4-aec0-3fb83a20328b/osd-block-275950b5-dcb3-4c3e-b0df-014b16755dc5", MetadataPath: "", WalPath: "", SkipLVRelease: false, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "lvm", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 1, Cluster: "ceph", UUID: "3206c1c0-7ea2-412b-bd42-708cfe5e4acb", DevicePartUUID: "", BlockPath: "/dev/ceph-140a1344-636d-4442-85b3-bb3cd18ca002/osd-block-3206c1c0-7ea2-412b-bd42-708cfe5e4acb", MetadataPath: "", WalPath: "", SkipLVRelease: false, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "lvm", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 2, Cluster: "ceph", UUID: "7ea5e98b-755c-4837-a2a3-9ad61e67cf6f", DevicePartUUID: "", BlockPath: "/dev/ceph-0c466524-57a3-4e5f-b4e3-04538ff0aced/osd-block-7ea5e98b-755c-4837-a2a3-9ad61e67cf6f", MetadataPath: "", WalPath: "", SkipLVRelease: false, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "lvm", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
		}
		newOSDs := []oposd.OSDInfo{
			{ID: 3, Cluster: "ceph", UUID: "35e61dbc-4455-45fd-b5c8-39be2a29db02", DevicePartUUID: "", BlockPath: "/dev/sdb", MetadataPath: "", WalPath: "", SkipLVRelease: true, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "raw", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 4, Cluster: "ceph", UUID: "f5c0ce2c-76ee-4cbf-94df-9e480da6c614", DevicePartUUID: "", BlockPath: "/dev/sdd", MetadataPath: "", WalPath: "", SkipLVRelease: true, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "raw", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 5, Cluster: "ceph", UUID: "4aadb152-2b30-477a-963e-44447ded6a66", DevicePartUUID: "", BlockPath: "/dev/sde", MetadataPath: "", WalPath: "", SkipLVRelease: true, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "raw", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
		}
		trimmedOSDs := appendOSDInfo(currentOSDs, newOSDs)
		assert.Equal(t, 6, len(trimmedOSDs))
	}
	// Set 3: no current OSDs (no LVM, just RAW)
	{
		currentOSDs := []oposd.OSDInfo{}
		newOSDs := []oposd.OSDInfo{
			{ID: 3, Cluster: "ceph", UUID: "35e61dbc-4455-45fd-b5c8-39be2a29db02", DevicePartUUID: "", BlockPath: "/dev/sdb", MetadataPath: "", WalPath: "", SkipLVRelease: true, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "raw", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 4, Cluster: "ceph", UUID: "f5c0ce2c-76ee-4cbf-94df-9e480da6c614", DevicePartUUID: "", BlockPath: "/dev/sdd", MetadataPath: "", WalPath: "", SkipLVRelease: true, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "raw", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
			{ID: 5, Cluster: "ceph", UUID: "4aadb152-2b30-477a-963e-44447ded6a66", DevicePartUUID: "", BlockPath: "/dev/sde", MetadataPath: "", WalPath: "", SkipLVRelease: true, Location: "root=default host=minikube rack=rack1 zone=b", LVBackedPV: false, CVMode: "raw", Store: "bluestore", TopologyAffinity: "topology.rook.io/rack=rack1"},
		}
		trimmedOSDs := appendOSDInfo(currentOSDs, newOSDs)
		assert.Equal(t, 3, len(trimmedOSDs))
	}
}

func TestIsSafeToUseRawMode(t *testing.T) {
	device := &DeviceOsdIDEntry{
		Config: DesiredDevice{
			Name:          "vda",
			OSDsPerDevice: 1,
		},
		DeviceInfo: &sys.LocalDisk{
			Name: "vda",
			Type: sys.DiskType,
		},
	}

	t.Run("safe if OSDs per device == 1 and metadata device is not specified", func(t *testing.T) {
		assert.True(t, isSafeToUseRawMode(device))
	})

	t.Run("not safe if device is a logical volume", func(t *testing.T) {
		device.Config.OSDsPerDevice = 1
		device.Config.MetadataDevice = ""
		device.DeviceInfo.Type = sys.LVMType
		assert.False(t, isSafeToUseRawMode(device))
		device.DeviceInfo.Type = sys.DiskType
	})

	t.Run("not safe if device is encrypted", func(t *testing.T) {
		device.Config.EncryptedDevice = true
		assert.False(t, isSafeToUseRawMode(device))
		device.Config.EncryptedDevice = false
	})

	t.Run("not safe if OSDs per device > 1", func(t *testing.T) {
		device.Config.OSDsPerDevice = 2
		assert.False(t, isSafeToUseRawMode(device))
	})

	t.Run("not safe if metadata device specified", func(t *testing.T) {
		device.Config.MetadataDevice = "vdb1"
		assert.False(t, isSafeToUseRawMode(device))
	})
}

func TestLVMModeAllowed(t *testing.T) {
	device := &DeviceOsdIDEntry{
		Config: DesiredDevice{
			Name: "vda",
		},
		DeviceInfo: &sys.LocalDisk{
			Type: sys.DiskType,
		},
	}
	storeConfig := &config.StoreConfig{EncryptedDevice: false}

	// disk
	assert.True(t, lvmModeAllowed(device, storeConfig))

	// lvm
	device.DeviceInfo.Type = sys.LVMType
	assert.True(t, lvmModeAllowed(device, storeConfig))

	// non-encrypted part
	device.DeviceInfo.Type = sys.PartType
	assert.True(t, lvmModeAllowed(device, storeConfig))

	// per-device encrypted part
	device.Config.EncryptedDevice = true
	assert.False(t, lvmModeAllowed(device, storeConfig))
	device.Config.EncryptedDevice = false

	// encrypted part
	storeConfig.EncryptedDevice = true
	assert.False(t, lvmModeAllowed(device, storeConfig))
}

func TestWipeDevicesFromOtherClusters(t *testing.T) {
	clusterInfo := cephclient.AdminTestClusterInfo("ns")
	clusterInfo.FSID = "c03d7353-96e5-4a41-98de-830dfff97d06"
	agent := &OsdAgent{clusterInfo: clusterInfo}

	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if slices.Contains(args, "raw") && slices.Contains(args, "list") {
			return cephVolumeRAWTestResult, nil
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	// `ceph-volume raw list` returns OSDs on "vdb" and "vdc" but only "vdb" should be zapped
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		devicePath := "/dev/vdb"
		logger.Infof("%s %v", command, args)

		if command == cryptsetupBinary && args[0] == "luksDump" {
			return luksDump, nil
		}

		// ZapDevice calls: stdbuf (ceph-volume lvm zap), umount, wipefs, ceph-bluestore-tool, dd
		if command == "stdbuf" {
			if !slices.Contains(args, "zap") || !slices.Contains(args, devicePath) {
				return "", errors.Errorf("device %s should not be zapped, got %v", devicePath, args)
			}
			return "", nil
		}
		if command == "umount" {
			return "not mounted", errors.New("not mounted")
		}
		if command == "wipefs" {
			if args[1] != devicePath {
				return "", errors.Errorf("device %s should not be zapped, got %s", devicePath, args[1])
			}
			return "", nil
		}
		if command == "ceph-bluestore-tool" {
			return "", nil
		}
		if command == "dd" {
			return "", nil
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	context := &clusterd.Context{
		Devices: []*sys.LocalDisk{{RealPath: "/dev/vdb"}},
	}
	context.Executor = executor
	err := agent.WipeDevicesFromOtherClusters(context)
	assert.NoError(t, err)

	// `ceph-volume raw list` returns dmcrypt devices on "vdb" and "vdc" but only "vdb" should be zapped
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if slices.Contains(args, "raw") && slices.Contains(args, "list") {
			return cephVolumeRAWEncryptedTestResult, nil
		}
		if command == cryptsetupBinary && args[0] == "status" && args[1] == "/dev/mapper/set2-data-0jkntr-block-dmcrypt" {
			return `type: LUKS1
			        device: /dev/vdb`,
				nil
		}
		if command == cryptsetupBinary && args[0] == "status" && args[1] == "/dev/mapper/set3-data-0sc77p-block-dmcrypt" {
			return `type: LUKS1
			        device: /dev/vdc`,
				nil
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}

	context = &clusterd.Context{
		Devices: []*sys.LocalDisk{{RealPath: "/dev/vdb"}},
	}
	context.Executor = executor
	err = agent.WipeDevicesFromOtherClusters(context)
	assert.NoError(t, err)

	// `ceph-volume raw list` returns empty but the expected device still has luks header with cephFSID from another cluster.
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if slices.Contains(args, "raw") && slices.Contains(args, "list") {
			return `{}`, nil // return empty
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	context = &clusterd.Context{
		Devices: []*sys.LocalDisk{{RealPath: "/dev/vdb", Filesystem: "crypto_LUKS"}},
	}
	context.Executor = executor
	zapped := false
	combined := executor.MockExecuteCommandWithCombinedOutput
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		if command == "stdbuf" || command == "wipefs" {
			zapped = true
		}
		return combined(command, args...)
	}
	agent.pvcBacked = true
	err = agent.WipeDevicesFromOtherClusters(context)
	assert.NoError(t, err)
	assert.True(t, zapped)

	// the LUKS header of a host-based raw OSD has its OSD fsid, so a closed one is never wiped, even if
	// the OSD is destroyed and its fsid is no longer in the OSD map
	agent.pvcBacked = false
	zapped = false
	err = agent.WipeDevicesFromOtherClusters(context)
	assert.NoError(t, err)
	assert.False(t, zapped)
	executor.MockExecuteCommandWithCombinedOutput = combined

	// `ceph-volume raw list` returns an LVM symlink path (/dev/rhel/ceph-data) while
	// the device RealPath is /dev/mapper/rhel-ceph--data. The device should still be
	// matched via DevLinks and zapped.
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if slices.Contains(args, "raw") && slices.Contains(args, "list") {
			return cephVolumeRAWLVMSymlinkTestResult, nil
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		devicePath := "/dev/mapper/rhel-ceph--data"

		// ZapDevice calls: stdbuf (ceph-volume lvm zap), umount, wipefs, ceph-bluestore-tool, dd
		if command == "stdbuf" {
			if !slices.Contains(args, "zap") || !slices.Contains(args, devicePath) {
				return "", errors.Errorf("expected device %s to be zapped but got %v", devicePath, args)
			}
			return "", nil
		}
		if command == "umount" {
			return "not mounted", errors.New("not mounted")
		}
		if command == "wipefs" {
			if args[1] != devicePath {
				return "", errors.Errorf("expected device %s to be zapped but got %v", devicePath, args)
			}
			return "", nil
		}
		if command == "ceph-bluestore-tool" {
			return "", nil
		}
		if command == "dd" {
			return "", nil
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	context = &clusterd.Context{
		Devices: []*sys.LocalDisk{{
			RealPath: "/dev/mapper/rhel-ceph--data",
			DevLinks: "/dev/rhel/ceph-data /dev/disk/by-id/dm-name-rhel-ceph--data /dev/mapper/rhel-ceph--data",
		}},
	}
	context.Executor = executor
	err = agent.WipeDevicesFromOtherClusters(context)
	assert.NoError(t, err)

	// `ceph-volume raw list` returns an entry for the separate metadata device of an
	// OSD, without "device" and "ceph_fsid". The metadata device (no DevLinks) must
	// not be zapped.
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		logger.Infof("%s %v", command, args)
		if slices.Contains(args, "raw") && slices.Contains(args, "list") {
			return `{
    "c21c3c5e-7a1d-4e5e-9a5d-2f1f6d0c1a11": {
        "device_db": "/dev/vdc",
        "osd_uuid": "c21c3c5e-7a1d-4e5e-9a5d-2f1f6d0c1a11"
    }
}`, nil
		}
		return "", errors.Errorf("unknown command %s %s", command, args)
	}
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		return "", errors.Errorf("no device should be zapped, got %s %v", command, args)
	}
	context = &clusterd.Context{
		Devices: []*sys.LocalDisk{{RealPath: "/dev/vdc"}},
	}
	context.Executor = executor
	err = agent.WipeDevicesFromOtherClusters(context)
	assert.NoError(t, err)
}

func TestGetOSDDiskToBeWipedEmptyPath(t *testing.T) {
	context := &clusterd.Context{
		Devices: []*sys.LocalDisk{{RealPath: "/dev/vdc"}},
	}
	osdDisk, encryptedBlock, err := getOSDDiskToBeWiped(context, "")
	assert.NoError(t, err)
	assert.Nil(t, osdDisk)
	assert.Empty(t, encryptedBlock)
}

func TestFindDeviceClass(t *testing.T) {
	tests := []struct {
		name       string
		devices    []DesiredDevice
		blockPath  string
		kernelName string
		devLinks   string
		want       string
	}{
		{"short name matches", []DesiredDevice{{Name: "vdb", DeviceClass: "fast"}}, "/dev/vdb", "vdb", "", "fast"},
		{"/dev/-prefixed name matches", []DesiredDevice{{Name: "/dev/vdb", DeviceClass: "fast"}}, "/dev/vdb", "vdb", "", "fast"},
		{"kernel-name fallback (LVM blockPath)", []DesiredDevice{{Name: "sdb", DeviceClass: "fast"}}, "/dev/ceph-abc/osd-block-xyz", "sdb", "", "fast"},
		{"fullpath via DevLinks", []DesiredDevice{{Name: "/dev/disk/by-id/wwn-0x123", DeviceClass: "fast"}}, "/dev/sda", "sda", "/dev/disk/by-id/wwn-0x123 /dev/disk/by-path/pci-foo", "fast"},
		{"fullpath without DevLinks does not match", []DesiredDevice{{Name: "/dev/disk/by-id/wwn-0x123", DeviceClass: "fast"}}, "/dev/sda", "sda", "", ""},
		{"no match returns empty", []DesiredDevice{{Name: "vdb", DeviceClass: "fast"}}, "/dev/vdc", "vdc", "", ""},
		{"filter entry skipped", []DesiredDevice{{Name: "vd.*", DeviceClass: "fast", IsFilter: true}}, "/dev/vdb", "vdb", "", ""},
		{"device-path filter skipped", []DesiredDevice{{Name: "/dev/vd.*", DeviceClass: "fast", IsDevicePathFilter: true}}, "/dev/vdb", "vdb", "", ""},
		{"entry without class skipped", []DesiredDevice{{Name: "vdb"}}, "/dev/vdb", "vdb", "", ""},
		{"empty list returns empty", nil, "/dev/vdb", "vdb", "", ""},
		{"entry without name skipped", []DesiredDevice{{DeviceClass: "fast"}}, "/dev/vdb", "vdb", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, findDeviceClass(tc.devices, tc.blockPath, tc.kernelName, tc.devLinks))
		})
	}
}

func TestGetCephVolumeRawOSDsHonorDeviceClass(t *testing.T) {
	executor := &exectest.MockExecutor{}
	executor.MockExecuteCommandWithOutput = func(command string, args ...string) (string, error) {
		if command == "stdbuf" && args[4] == "raw" && args[5] == "list" {
			return cephVolumeRAWTestResult, nil
		}
		if command == "lsblk" && (args[0] == "/dev/vdb" || args[0] == "/dev/vdc") {
			base := strings.TrimPrefix(args[0], "/dev/")
			return fmt.Sprintf(`SIZE="17179869184" ROTA="1" RO="0" TYPE="disk" PKNAME="" NAME="%s" KNAME="%s"`, args[0], base), nil
		}
		if command == "udevadm" {
			return "", nil
		}
		if command == "sgdisk" {
			return "Disk identifier (GUID): 18484D7E-5287-4CE9-AC73-D02FB69055CE", nil
		}
		return "", errors.Errorf("unknown command: %s, args: %#v", command, args)
	}
	clusterInfo := &cephclient.ClusterInfo{Namespace: "name"}
	ctx := &clusterd.Context{Executor: executor, Clientset: test.New(t, 3)}

	tests := []struct {
		name       string
		perNode    string
		devices    []DesiredDevice
		wantPerDev map[string]string
	}{
		{
			name:       "per-device class wins over disk-derived class",
			devices:    []DesiredDevice{{Name: "vdb", DeviceClass: "fast"}},
			wantPerDev: map[string]string{"/dev/vdb": "fast", "/dev/vdc": "hdd"},
		},
		{
			name:       "per-node class only (no per-device) applies to all OSDs",
			perNode:    "slow",
			devices:    []DesiredDevice{{Name: "vdb"}, {Name: "vdc"}},
			wantPerDev: map[string]string{"/dev/vdb": "slow", "/dev/vdc": "slow"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(oposd.CrushDeviceClassVarName, tc.perNode)
			osds, err := GetCephVolumeRawOSDs(ctx, clusterInfo, "4bfe8b72-5e69-4330-b6c0-4d914db8ab89", "", "", "", false, false, tc.devices)
			assert.NoError(t, err)
			require.Len(t, osds, 2)
			got := map[string]string{}
			for _, o := range osds {
				got[o.BlockPath] = o.DeviceClass
			}
			assert.Equal(t, tc.wantPerDev, got)
		})
	}
}

func TestUpdateLVMConfig(t *testing.T) {
	originalLVMConfPath := lvmConfPath
	defer func() { lvmConfPath = originalLVMConfPath }()

	sampleConf := `udev_sync = 1
allow_changes_with_duplicate_pvs = 0
udev_rules = 1
use_lvmetad = 1
obtain_device_list_from_udev = 1
scan = [ "/dev" ]
	# filter = [ "a|.*|" ]
`

	setupConfFile := func(t *testing.T) {
		t.Helper()
		f, err := os.CreateTemp("", "lvmconf")
		require.NoError(t, err)
		t.Cleanup(func() { os.Remove(f.Name()) })
		_, err = f.WriteString(sampleConf)
		require.NoError(t, err)
		require.NoError(t, f.Close())
		lvmConfPath = f.Name()
	}

	t.Run("not on PVC rejects RBD devices so lvs does not block on them", func(t *testing.T) {
		setupConfFile(t)
		err := UpdateLVMConfig(&clusterd.Context{}, false, false)
		require.NoError(t, err)
		output, err := os.ReadFile(lvmConfPath)
		require.NoError(t, err)
		assert.Contains(t, string(output), `filter = [ "r|^/dev/rbd.*|", "a|.*|" ]`)
	})

	t.Run("on PVC does not add an RBD filter", func(t *testing.T) {
		setupConfFile(t)
		err := UpdateLVMConfig(&clusterd.Context{}, true, false)
		require.NoError(t, err)
		output, err := os.ReadFile(lvmConfPath)
		require.NoError(t, err)
		assert.NotContains(t, string(output), "rbd")
		assert.Contains(t, string(output), `filter = [ "a|^/mnt/.*|", "r|.*|" ]`)
	})

	t.Run("LV-backed PVCs reject loopback and RBD devices", func(t *testing.T) {
		setupConfFile(t)
		err := UpdateLVMConfig(&clusterd.Context{}, true, true)
		require.NoError(t, err)
		output, err := os.ReadFile(lvmConfPath)
		require.NoError(t, err)
		assert.Contains(t, string(output), `filter = [ "a|^/mnt/.*|", "r|^/dev/loop.*|", "r|^/dev/rbd.*|", "a|^/dev/.*|", "r|.*|" ]`)
	})
}

// forwardCombinedOutput sends a prepare, which is run for its combined output, to the executor's
// MockExecuteCommand, where the LVM mode tests validate the arguments of every ceph-volume call
func forwardCombinedOutput(executor *exectest.MockExecutor) {
	executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
		return "", executor.ExecuteCommand(command, args...)
	}
}

func TestInitializeDevicesLVMModeRedactsPrepareOutput(t *testing.T) {
	// ceph-volume echoes the output of a command that fails, so its output is not guaranteed to be
	// free of secrets. The lv_tags line stands for any that reach it.
	const lockboxSecret = "EXAMPLELOCKBOXSECRET00000000000000000004"
	prepareOutput := "--> Zapping: /dev/ceph-vg/osd-block-1\n stdout: ceph.cephx_lockbox_secret=" + lockboxSecret + ",ceph.osd_id=1\n"

	layouts := []struct {
		name    string
		devices *DeviceOsdMapping
		context *clusterd.Context
	}{
		{
			name: "device",
			devices: &DeviceOsdMapping{Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Config: DesiredDevice{Name: "/dev/sda"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			}},
			context: &clusterd.Context{},
		},
		{
			name: "device with a metadata partition",
			devices: &DeviceOsdMapping{Entries: map[string]*DeviceOsdIDEntry{
				"sda": {Data: -1, Config: DesiredDevice{Name: "/dev/sda", MetadataDevice: "sdb1"}, DeviceInfo: &sys.LocalDisk{Type: sys.DiskType}},
			}},
			context: &clusterd.Context{Devices: []*sys.LocalDisk{{Name: "sdb1", Type: sys.PartType}}},
		},
	}
	outcomes := []struct {
		name       string
		prepareErr error
	}{
		{name: "success"},
		{name: "failure", prepareErr: errors.New("exit status 1")},
	}

	for _, layout := range layouts {
		for _, outcome := range outcomes {
			t.Run(layout.name+" "+outcome.name, func(t *testing.T) {
				useCephVolumeLogDir(t)

				executor := &exectest.MockExecutor{}
				executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
					return prepareOutput, outcome.prepareErr
				}
				layout.context.Executor = executor
				a := &OsdAgent{clusterInfo: &cephclient.ClusterInfo{}, nodeName: "node1", storeConfig: config.StoreConfig{StoreType: "bluestore"}}
				logBuf := captureLogsAtLevel(t, capnslog.INFO)

				err := a.initializeDevicesLVMMode(layout.context, layout.devices)

				if outcome.prepareErr != nil {
					require.Error(t, err)
					assert.NotContains(t, err.Error(), lockboxSecret)
				} else {
					require.NoError(t, err)
				}
				logOutput := logBuf.String()
				assert.NotContains(t, logOutput, lockboxSecret)
				// the output is still printed, masked rather than withheld
				assert.Contains(t, logOutput, "ceph.cephx_lockbox_secret=*****,ceph.osd_id=1")
			})
		}
	}
}

// cephVolumeOutputWithSecret stands for any secret reaching ceph-volume's terminal output, which it
// echoes from a command that fails: ceph-authtool quotes the key it could not decode
func cephVolumeOutputWithSecret(osdKey string) string {
	return "--> Creating keyring file for osd.1\n stderr: can't decode key '" + osdKey + "'\n"
}

func TestPrepareOutputIsRedacted(t *testing.T) {
	// the output of a prepare is logged, and wrapped into the error a failed prepare returns, which
	// is recorded in the OSD status ConfigMap
	osdKey := fakeCephxKey(2, 32, 0x55)
	newAgent := func() *OsdAgent {
		return &OsdAgent{
			clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 20, Minor: 2, Extra: 0}},
			nodeName:    "node1",
			storeConfig: config.StoreConfig{StoreType: "bluestore"},
		}
	}
	prepares := []struct {
		name string
		run  func(context *clusterd.Context) error
	}{
		{
			name: "pvc",
			run: func(context *clusterd.Context) error {
				devices := &DeviceOsdMapping{Entries: map[string]*DeviceOsdIDEntry{
					"data": {Data: -1, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k"}},
				}}
				_, _, _, err := newAgent().initializeBlockPVC(context, devices, false)
				return err
			},
		},
		{
			name: "raw device",
			run: func(context *clusterd.Context) error {
				devices := &DeviceOsdMapping{Entries: map[string]*DeviceOsdIDEntry{
					"sdb": {Data: -1, Config: DesiredDevice{Name: "sdb"}},
				}}
				_, err := newAgent().initializeDevicesRawMode(context, devices)
				return err
			},
		},
	}
	outcomes := []struct {
		name       string
		prepareErr error
	}{
		{name: "success"},
		{name: "failure", prepareErr: errors.New("exit status 1")},
	}

	for _, prepare := range prepares {
		for _, outcome := range outcomes {
			t.Run(prepare.name+" "+outcome.name, func(t *testing.T) {
				executor := &exectest.MockExecutor{}
				executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
					if command == "stdbuf" && slices.Contains(args, "prepare") {
						return cephVolumeOutputWithSecret(osdKey), outcome.prepareErr
					}
					return "", errors.Errorf("unknown command %s %v", command, args)
				}
				logBuf := captureLogsAtLevel(t, capnslog.INFO)

				err := prepare.run(&clusterd.Context{Executor: executor})

				if outcome.prepareErr != nil {
					require.Error(t, err)
					assert.NotContains(t, err.Error(), osdKey)
					assert.Contains(t, err.Error(), "can't decode key '*****'")
				} else {
					require.NoError(t, err)
					// the output is still printed, masked rather than withheld
					assert.Contains(t, logBuf.String(), "can't decode key '*****'")
				}
				assert.NotContains(t, logBuf.String(), osdKey)
			})
		}
	}
}

func TestPrepareLogsCephVolumeToPrivateDir(t *testing.T) {
	const cvLog = "[2026-12-09 21:12:53,275][ceph_volume.devices.raw.prepare][ERROR ] raw prepare was unable to complete\n"
	newAgent := func() *OsdAgent {
		return &OsdAgent{
			clusterInfo: &cephclient.ClusterInfo{CephVersion: cephver.CephVersion{Major: 20, Minor: 2, Extra: 0}},
			nodeName:    "set1-data-0-rpf2k",
			storeConfig: config.StoreConfig{StoreType: "bluestore"},
		}
	}
	prepares := []struct {
		name string
		run  func(context *clusterd.Context) error
	}{
		{
			name: "pvc",
			run: func(context *clusterd.Context) error {
				devices := &DeviceOsdMapping{Entries: map[string]*DeviceOsdIDEntry{
					"data": {Data: -1, Config: DesiredDevice{Name: "/mnt/set1-data-0-rpf2k"}},
				}}
				_, _, _, err := newAgent().initializeBlockPVC(context, devices, false)
				return err
			},
		},
		{
			name: "raw device",
			run: func(context *clusterd.Context) error {
				devices := &DeviceOsdMapping{Entries: map[string]*DeviceOsdIDEntry{
					"sdb": {Data: -1, Config: DesiredDevice{Name: "sdb"}},
				}}
				_, err := newAgent().initializeDevicesRawMode(context, devices)
				return err
			},
		},
	}
	outcomes := []struct {
		name       string
		prepareErr error
	}{
		{name: "success"},
		{name: "failure", prepareErr: errors.New("exit status 1")},
	}

	for _, prepare := range prepares {
		for _, outcome := range outcomes {
			t.Run(prepare.name+" "+outcome.name, func(t *testing.T) {
				logDir := useCephVolumeLogDir(t)

				var logPaths []string
				var logDirMode os.FileMode
				executor := &exectest.MockExecutor{}
				executor.MockExecuteCommandWithCombinedOutput = func(command string, args ...string) (string, error) {
					if command == "stdbuf" && slices.Contains(args, "prepare") {
						i := slices.Index(args, "--log-path")
						require.NotEqual(t, -1, i, "ceph-volume was not given a log path")
						logPath := args[i+1]
						logPaths = append(logPaths, logPath)
						fi, err := os.Stat(logPath)
						require.NoError(t, err)
						logDirMode = fi.Mode().Perm()
						require.NoError(t, os.WriteFile(filepath.Join(logPath, "ceph-volume.log"), []byte(cvLog), 0o600))
						return "", outcome.prepareErr
					}
					return "", errors.Errorf("unknown command %s %v", command, args)
				}
				logBuf := captureLogsAtLevel(t, capnslog.INFO)

				err := prepare.run(&clusterd.Context{Executor: executor})

				assert.Equal(t, []string{logDir}, logPaths)
				assert.Equal(t, os.FileMode(0o700), logDirMode)
				if outcome.prepareErr != nil {
					require.Error(t, err)
					// a failed prepare prints the log it read from the private directory
					assert.Contains(t, logBuf.String(), cvLog)
				} else {
					require.NoError(t, err)
				}
			})
		}
	}
}

func TestGetCephVolumeRawOSDsDeviceClassOfEncryptedHostOSD(t *testing.T) {
	mapper := "/dev/mapper/ceph-9d1b4c0e-6f7a-4f53-9a8e-1f2b3c4d5e6f-vdb-block-dmcrypt"
	rawList := fmt.Sprintf(`{"9d1b4c0e-6f7a-4f53-9a8e-1f2b3c4d5e6f": {"ceph_fsid": "4bfe8b72-5e69-4330-b6c0-4d914db8ab89",
		"device": %q, "osd_id": 3, "osd_uuid": "9d1b4c0e-6f7a-4f53-9a8e-1f2b3c4d5e6f", "type": "bluestore"}}`, mapper)
	executor := &exectest.MockExecutor{MockExecuteCommandWithOutput: func(command string, args ...string) (string, error) {
		switch {
		case command == "stdbuf" && args[4] == "raw" && args[5] == "list":
			return rawList, nil
		case command == cryptsetupBinary && args[0] == "status" && args[1] == mapper:
			return "type: LUKS2\n  device:  /dev/vdb\n", nil
		case command == "lsblk":
			return fmt.Sprintf(`SIZE="17179869184" ROTA="1" RO="0" TYPE="disk" PKNAME="" NAME="%s" KNAME="%s"`, args[0], strings.TrimPrefix(args[0], "/dev/")), nil
		case command == "udevadm", command == "sgdisk":
			return "", nil
		}
		return "", errors.Errorf("unknown command: %s, args: %#v", command, args)
	}}
	ctx := &clusterd.Context{Executor: executor, Clientset: test.New(t, 3)}
	// the per-device class is set on the disk, not on the mapper ceph-volume reports
	osds, err := GetCephVolumeRawOSDs(ctx, &cephclient.ClusterInfo{Namespace: "name"}, "4bfe8b72-5e69-4330-b6c0-4d914db8ab89", "", "", "", false, false,
		[]DesiredDevice{{Name: "vdb", DeviceClass: "fast", EncryptedDevice: true}})
	require.NoError(t, err)
	require.Len(t, osds, 1)
	assert.Equal(t, "fast", osds[0].DeviceClass)
}
