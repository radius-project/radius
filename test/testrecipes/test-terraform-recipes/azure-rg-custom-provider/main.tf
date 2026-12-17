terraform {
  required_providers {
    azurerm = {
      source                = "hashicorp/azurerm"
      version               = "~> 4.54"
      configuration_aliases = [azurerm.custom]
    }
  }
}

resource "azurerm_resource_group" "test_rg" {
  provider = azurerm.custom
  name     = var.name
  location = var.location
}
