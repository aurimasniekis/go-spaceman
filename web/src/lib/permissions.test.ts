import { grantablePermissions } from './permissions'

describe('grantablePermissions', () => {
  it('offers a viewer only viewer permissions, including the own-item reads', () => {
    const p = grantablePermissions('viewer', 'spc_1')
    expect(p).toContain('inbox:read_own')
    expect(p).toContain('queue:read_own')
    expect(p).not.toContain('inbox:write')
  })
  it('offers an operator its own and the viewer permissions', () => {
    const p = grantablePermissions('operator', 'spc_1')
    expect(p).toEqual(expect.arrayContaining(['inbox:write', 'inbox:read_own', 'run:control']))
    expect(p).not.toContain('terminal:takeover')
  })
  it('offers global-only permissions only in *', () => {
    expect(grantablePermissions('viewer', '*')).toContain('node:read')
    expect(grantablePermissions('viewer', 'spc_1')).not.toContain('node:read')
    expect(grantablePermissions('admin', '*')).toContain('user:write')
    expect(grantablePermissions('admin', 'spc_1')).not.toContain('user:write')
    expect(grantablePermissions('admin', 'spc_1')).toContain('terminal:takeover')
  })
})
