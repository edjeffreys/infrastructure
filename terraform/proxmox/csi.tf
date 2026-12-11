# API identity for proxmox-csi-plugin (kubernetes/proxmox-csi). The secret is
# only readable from state: copy it into 1Password after apply.
resource "proxmox_virtual_environment_role" "csi" {
  role_id = "CSI"
  privileges = [
    "Datastore.Allocate",
    "Datastore.AllocateSpace",
    "Datastore.Audit",
    "VM.Audit",
    "VM.Config.Disk",
  ]
}

resource "proxmox_virtual_environment_user" "csi" {
  user_id = "kubernetes-csi@pve"
  comment = "proxmox-csi-plugin, managed by Terraform"
}

resource "proxmox_virtual_environment_user_token" "csi" {
  user_id               = proxmox_virtual_environment_user.csi.user_id
  token_name            = "csi"
  privileges_separation = true
}

# A privilege-separated token gets the intersection of the user's and its own
# ACLs, so both need the role.
resource "proxmox_virtual_environment_acl" "csi_user" {
  user_id   = proxmox_virtual_environment_user.csi.user_id
  path      = "/"
  role_id   = proxmox_virtual_environment_role.csi.role_id
  propagate = true
}

resource "proxmox_virtual_environment_acl" "csi_token" {
  token_id  = proxmox_virtual_environment_user_token.csi.id
  path      = "/"
  role_id   = proxmox_virtual_environment_role.csi.role_id
  propagate = true
}

output "csi_token_id" {
  value = proxmox_virtual_environment_user_token.csi.id
}

output "csi_token_secret" {
  value     = proxmox_virtual_environment_user_token.csi.value
  sensitive = true
}
