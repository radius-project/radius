extension radius
extension aws

resource env 'Applications.Core/environments@2023-10-01-preview' = {
  name: 'prefetch'
  location: 'global'
  properties: {
    compute: {
      kind: 'kubernetes'
      namespace: 'default'
    }
  }
}
