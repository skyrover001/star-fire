import { flushPromises, mount } from '@vue/test-utils';
import { beforeEach, describe, expect, it, vi } from 'vitest';

import PriceCaps from './index.vue';

const { get, put } = vi.hoisted(() => ({ get: vi.fn(), put: vi.fn() }));
vi.mock('#/api/request', () => ({ requestClient: { get, put } }));
vi.mock('#/locales', () => ({ $t: (key: string) => key }));
vi.mock('ant-design-vue', () => ({ message: { success: vi.fn(), error: vi.fn() } }));

describe('cached input price cap', () => {
  beforeEach(() => {
    vi.resetAllMocks();
    put.mockResolvedValue({});
  });

  it.each([
    [null, 0, 'business.analytics.cacheCapUnconfirmed'],
    [null, 0.25, '¥0.25'],
    ['bounded', 0, 'business.analytics.cacheCapFree'],
    ['unlimited', 0, 'business.analytics.cacheCapUnlimited'],
  ])('displays mode %s and price %s', async (mode, price, label) => {
    get.mockResolvedValue({ price_caps: [{ id: '1', model: 'm', cache_cap_mode: mode, max_cippm: price, max_ippm: 0, max_oppm: 0 }] });
    const page = mount(PriceCaps, { global: { mocks: { $t: (key: string) => key } } });
    await flushPromises();
    expect(page.get('tbody tr').text()).toContain(label);
    page.unmount();
  });

  it.each(['bounded', 'unlimited'])('requires confirmation of a legacy zero before saving %s', async (mode) => {
    get.mockResolvedValue({ price_caps: [{ id: '1', model: 'm', cache_cap_mode: null, max_cippm: 0, max_ippm: 0, max_oppm: 0 }] });
    const page = mount(PriceCaps, { global: { mocks: { $t: (key: string) => key } } });
    await flushPromises();
    await page.get('tbody button').trigger('click');
    const save = page.findAll('button').find(button => button.text() === 'business.analytics.save')!;
    await save.trigger('click');
    expect(put).not.toHaveBeenCalled();
    await page.get('#cache-cap-mode').setValue(mode);
    await save.trigger('click');
    expect(put).toHaveBeenCalledWith('/user/price-caps/m', {
      max_ippm: 0, max_oppm: 0, cache_cap_mode: mode, ...(mode === 'bounded' ? { max_cippm: 0 } : {}),
    });
    await flushPromises();
    page.unmount();
  });
});
