# Token made by hand, like the CSI one: see README.md.
resource "proxmox_virtual_environment_user" "pve_exporter" {
  user_id = "prometheus@pve"
  comment = "prometheus-pve-exporter, managed by Terraform"
}

resource "proxmox_virtual_environment_acl" "pve_exporter_user" {
  user_id   = proxmox_virtual_environment_user.pve_exporter.user_id
  path      = "/"
  role_id   = "PVEAuditor"
  propagate = true
}

resource "proxmox_virtual_environment_acl" "pve_exporter_token" {
  token_id  = "${proxmox_virtual_environment_user.pve_exporter.user_id}!exporter"
  path      = "/"
  role_id   = "PVEAuditor"
  propagate = true
}
