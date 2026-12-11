# API identity for proxmox-csi-plugin (kubernetes/proxmox-csi). The token
# itself is not managed here: see terraform/proxmox/README.md.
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

# Reading another user's token needs User.Modify, which the PVEAuditor plan
# token lacks, so refreshing it failed every PR plan. Forgotten, not destroyed.
removed {
  from = proxmox_virtual_environment_user_token.csi
  lifecycle {
    destroy = false
  }
}

# A privilege-separated token gets the intersection of the user's and its own
# ACLs, so both need the role.
resource "proxmox_acl" "csi_user" {
  user_id   = proxmox_virtual_environment_user.csi.user_id
  path      = "/"
  role_id   = proxmox_virtual_environment_role.csi.role_id
  propagate = true
}

resource "proxmox_acl" "csi_token" {
  token_id  = "${proxmox_virtual_environment_user.csi.user_id}!csi"
  path      = "/"
  role_id   = proxmox_virtual_environment_role.csi.role_id
  propagate = true
}

moved {
  from = proxmox_virtual_environment_acl.csi_user
  to   = proxmox_acl.csi_user
}

moved {
  from = proxmox_virtual_environment_acl.csi_token
  to   = proxmox_acl.csi_token
}
