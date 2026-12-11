# Lets PR plans check the Talos ISO URL for upstream changes (query-url-metadata).
# Metadata only: downloading also needs Datastore.AllocateTemplate. See README.md.
resource "proxmox_virtual_environment_role" "tofu_plan_network" {
  role_id    = "TofuPlanNetwork"
  privileges = ["Sys.AccessNetwork"]
}

resource "proxmox_acl" "tofu_plan_network" {
  token_id  = "tofu@pve!plan"
  path      = "/nodes/${local.pve_node}"
  role_id   = proxmox_virtual_environment_role.tofu_plan_network.role_id
  propagate = false
}

# An ACL on a path replaces what the token inherits from / there, so the
# node needs PVEAuditor restated or the token loses it.
resource "proxmox_acl" "tofu_plan_node_auditor" {
  token_id  = "tofu@pve!plan"
  path      = "/nodes/${local.pve_node}"
  role_id   = "PVEAuditor"
  propagate = true
}
