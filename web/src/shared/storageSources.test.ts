import { describe, expect, it } from 'vitest'
import { createS3StorageSource, normalizeStorageSources, validateStorageSources } from './storageSources'

describe('storageSources validation', () => {
  it('defaults new S3 source region to empty instead of auto', () => {
    const source = createS3StorageSource(normalizeStorageSources([]))
    expect(source.s3_region).toBe('')
    expect(source.s3_endpoint).toBe('')
  })

  it('rejects empty or auto region when using AWS S3 default endpoint', () => {
    for (const region of ['', 'auto', 'AUTO']) {
      const errors = validateStorageSources([
        {
          id: 'aws-1',
          name: 'AWS S3',
          type: 's3',
          enabled: true,
          public_base_url: '',
          s3_endpoint: '',
          s3_region: region,
          s3_bucket: 'my-bucket',
          s3_prefix: '',
          s3_access_key_id: 'ak',
          s3_access_key_secret: 'sk',
          s3_force_path_style: false
        }
      ], 'aws-1')
      expect(errors.some(msg => msg.includes('Region'))).toBe(true)
    }
  })

  it('accepts concrete region for AWS S3 and auto/empty region for custom endpoints', () => {
    expect(validateStorageSources([
      {
        id: 'aws-1',
        name: 'AWS S3',
        type: 's3',
        enabled: true,
        public_base_url: '',
        s3_endpoint: '',
        s3_region: 'ap-northeast-1',
        s3_bucket: 'my-bucket',
        s3_prefix: '',
        s3_access_key_id: 'ak',
        s3_access_key_secret: 'sk',
        s3_force_path_style: false
      },
      {
        id: 'r2-1',
        name: 'R2',
        type: 's3',
        enabled: true,
        public_base_url: '',
        s3_endpoint: 'https://account.r2.cloudflarestorage.com',
        s3_region: 'auto',
        s3_bucket: 'my-bucket',
        s3_prefix: '',
        s3_access_key_id: 'ak',
        s3_access_key_secret: 'sk',
        s3_force_path_style: false
      }
    ], 'aws-1')).toEqual([])
  })
})
