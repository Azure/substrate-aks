targetScope = 'subscription'

param location string
param resourceGroupName string
param installationId string
param databaseBackend string
param databaseLocation string
param databaseSkuName string
@allowed(['Burstable', 'GeneralPurpose', 'MemoryOptimized'])
param databaseSkuTier string
param vaultName string
param operatorObjectId string
@allowed(['User', 'ServicePrincipal', 'Group'])
param operatorPrincipalType string
param monitoringEnabled bool
param monitoringLocation string

resource group 'Microsoft.Resources/resourceGroups@2024-03-01' = {
  name: resourceGroupName
  location: location
  tags: {
    'substrate-aks-installation': installationId
    'substrate-aks-database': databaseBackend
    'substrate-aks-database-location': databaseLocation
    'substrate-aks-database-sku': databaseSkuName
    'substrate-aks-database-sku-tier': databaseSkuTier
    'substrate-aks-monitoring': string(monitoringEnabled)
    'substrate-aks-monitoring-location': monitoringEnabled ? monitoringLocation : ''
  }
}

module vault 'vault.bicep' = {
  name: 'substrate-vault-${installationId}'
  scope: group
  params: {
    location: location
    installationId: installationId
    vaultName: vaultName
    operatorObjectId: operatorObjectId
    operatorPrincipalType: operatorPrincipalType
  }
}
