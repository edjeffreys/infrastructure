terraform {
  required_version = ">= 1.13.0"
  required_providers {
    proxmox = {
      source  = "bpg/proxmox"
      version = "0.125.2"
    }
  }
}

# Authenticates with PROXMOX_VE_API_TOKEN: tofu@pve!plan (PVEAuditor) for PR
# plans, tofu@pve!apply (Administrator) for applies. See .github/workflows/tofu.yaml.
provider "proxmox" {
  endpoint = var.proxmox_endpoint
  insecure = var.proxmox_insecure
  tmp_dir  = "/var/tmp"
}
