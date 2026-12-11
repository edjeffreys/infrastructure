# One-off: adopts the existing VMs into the fresh Garage state (Terraform Cloud
# state was never exportable). Delete this file after the first apply.
# The ISO is not imported: Proxmox does not keep its URL, so an import plans a
# delete-and-redownload. overwrite_unmanaged on the resource re-downloads in place.

import {
  to = proxmox_virtual_environment_vm.talos-cp-0
  id = "proxmox-mini-1/630"
}

import {
  to = proxmox_virtual_environment_vm.talos-worker-0
  id = "proxmox-mini-1/631"
}

import {
  to = proxmox_virtual_environment_vm.talos-worker-pia-0
  id = "proxmox-mini-1/632"
}

import {
  to = proxmox_virtual_environment_vm.talos-cp-1
  id = "proxmox-mini-1/633"
}

import {
  to = proxmox_virtual_environment_vm.talos-cp-2
  id = "proxmox-mini-1/634"
}

import {
  to = proxmox_virtual_environment_vm.talos-worker-1
  id = "proxmox-mini-1/635"
}

import {
  to = proxmox_virtual_environment_vm.talos-worker-2
  id = "proxmox-mini-1/636"
}

import {
  to = proxmox_virtual_environment_vm.talos-worker-pia-1
  id = "proxmox-mini-1/637"
}
