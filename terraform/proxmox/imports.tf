# One-off: adopts the existing VMs into the fresh Garage state (Terraform Cloud
# state was never exportable). Delete this file after the first apply.

import {
  to = proxmox_download_file.talos_worker_image
  id = "proxmox-mini-1/local:iso/talos-worker.iso"
}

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
