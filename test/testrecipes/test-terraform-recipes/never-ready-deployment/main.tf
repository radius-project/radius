terraform {
  required_providers {
    kubernetes = {
      source  = "hashicorp/kubernetes"
      version = ">= 2.37.1"
    }
  }
}

variable "context" {
  description = "This variable contains Radius recipe context."
  type        = any
}

variable "image" {
  description = "The container image to run."
  type        = string
}

# The readiness probe targets a port nothing listens on, so the rollout never completes. Terraform
# waits for the rollout until the create timeout, keeping the Radius resource in a non-terminal
# provisioning state for that long.
resource "kubernetes_deployment" "never_ready" {
  metadata {
    name      = var.context.resource.name
    namespace = var.context.runtime.kubernetes.namespace
  }

  spec {
    replicas = 1

    selector {
      match_labels = {
        app = var.context.resource.name
      }
    }

    template {
      metadata {
        labels = {
          app = var.context.resource.name
        }
      }

      spec {
        container {
          name  = "app"
          image = var.image

          readiness_probe {
            tcp_socket {
              port = 1
            }
            period_seconds = 2
          }
        }
      }
    }
  }

  timeouts {
    create = "1m"
  }
}
