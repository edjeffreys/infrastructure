terraform {
  # Garage on TrueNAS, shared with edjeffreys/firewall, which reads this state
  # for the Talos MACs. Credentials come from AWS_ACCESS_KEY_ID and
  # AWS_SECRET_ACCESS_KEY. No use_lockfile: the workflow's concurrency group
  # serialises applies, and plans run with -lock=false.
  backend "s3" {
    bucket = "tofu-state"
    key    = "proxmox/terraform.tfstate"
    region = "garage"
    endpoints = {
      s3 = "http://10.60.0.233:30188"
    }
    use_path_style              = true
    skip_credentials_validation = true
    skip_region_validation      = true
    skip_requesting_account_id  = true
    skip_metadata_api_check     = true
    skip_s3_checksum            = true
  }

  encryption {
    key_provider "pbkdf2" "state" {
      passphrase = var.state_passphrase
    }
    method "aes_gcm" "state" {
      keys = key_provider.pbkdf2.state
    }
    # Reads the unencrypted state migrated from Terraform Cloud. Remove after
    # the first apply, which re-encrypts it.
    method "unencrypted" "migration" {}

    state {
      method = method.aes_gcm.state
      fallback {
        method = method.unencrypted.migration
      }
    }
    plan {
      method = method.aes_gcm.state
    }
  }
}
