<script lang="ts">
  // Shown for apps whose first visitor becomes the administrator, until their owner publishes them.
  import { api, errorMessage, type ServiceDetail } from '../lib/api';
  import { toast } from '../lib/toast.svelte';
  import { t } from '../lib/i18n.svelte';
  import Icon from './Icon.svelte';

  let { detail, reload, canEdit }: { detail: ServiceDetail; reload: () => Promise<void>; canEdit: boolean } = $props();
  let busy = $state(false);

  async function publish() {
    busy = true;
    try {
      await api.publishService(detail.service.id);
      toast.success(t('{name} is public now. Open it and finish its setup.', { name: detail.service.name }));
      await reload();
    } catch (e) {
      toast.error(errorMessage(e));
    } finally {
      busy = false;
    }
  }
</script>

{#if detail.domains.some((d) => !d.published)}
  <div class="alert info">
    <Icon name="globe" />
    <div style="flex:1">
      <b>{t('Not public yet')}</b>
      <p class="small">{t('Whoever opens this app first can take it over: it asks for its administrator account, or starts with a well-known password. Publish it when it runs and you are ready to set it up right away.')}</p>
    </div>
    {#if canEdit}<button class="sm primary" onclick={publish} disabled={busy}>{#if busy}<span class="spinner"></span>{/if}{t('Publish')}</button>{/if}
  </div>
{/if}
