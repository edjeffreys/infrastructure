variable "proxmox_endpoint" {
  description = "target proxmox node"
  type        = string
  default     = "https://10.0.0.2:8006/"
}

variable "proxmox_insecure" {
  description = "false if endpoint it https"
  type        = bool
  default     = true
}

variable "state_passphrase" {
  description = "Encrypts state and plans. edjeffreys/firewall uses the same one to read this state."
  type        = string
  sensitive   = true
}
