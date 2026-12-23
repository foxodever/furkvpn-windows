<script lang="ts">
  // Settings → «Проксировать сервера» (experimental): the switch and the servers it goes for. A
  // home server the network doesn't let through is reached through a bypass server.
  import Dialog from "./Dialog.svelte";
  import Switch from "./Switch.svelte";
  import Checkbox from "./Checkbox.svelte";
  import FlagAvatar from "./FlagAvatar.svelte";
  import { app, act, setSetting } from "../lib/state.svelte";
  import { t } from "../lib/i18n";

  let { onclose }: { onclose: () => void } = $props();

  const chain = $derived(app.chain);
  const chosen = $derived(new Set(chain.chosen));

  const setServer = (key: string, enabled: boolean) => act("setChainServer", { key, enabled });
</script>

<Dialog sheet title={t("settings_chain")} {onclose}>
  <div class="body-medium muted text">{t("chain_text")}</div>
  <button class="list-item interactive pick" onclick={() => setSetting("chain", !chain.enabled)}>
    <span class="body-large grow">{t("chain_enable")}</span>
    <Switch checked={chain.enabled} onchange={(v) => setSetting("chain", v)} />
  </button>
  <div class="row hint" class:dim={!chain.enabled}>
    <span class="body-medium muted grow">{t(chain.listed ? "chain_servers_hint_listed" : "chain_servers_hint")}</span>
    <!-- Only when something was changed by hand. -->
    {#if chain.changed}
      <button class="btn text interactive" disabled={!chain.enabled} onclick={() => act("resetChain")}>{t("chain_reset")}</button>
    {/if}
  </div>
  <div class:dim={!chain.enabled} inert={!chain.enabled}>
    {#each chain.servers as server (server.key)}
      {#if server.kind === "separator"}
        <div class="label-large primary-text section">{server.title}</div>
      {:else}
        {@const checked = chosen.has(server.key)}
        <div
          class="list-item interactive pick"
          role="button"
          tabindex={chain.enabled ? 0 : -1}
          aria-disabled={!chain.enabled}
          onclick={() => setServer(server.key, !checked)}
          onkeydown={(e) => e.key === "Enter" && setServer(server.key, !checked)}
        >
          <FlagAvatar flag={server.flag} kind={server.kind} size={36} />
          <span class="body-large grow ellipsis">{server.title}</span>
          <span class="tick"><Checkbox {checked} onchange={(v) => setServer(server.key, v)} /></span>
        </div>
      {/if}
    {/each}
  </div>
</Dialog>

<style>
  .text {
    padding: 0 24px 8px;
  }
  .pick {
    width: 100%;
    padding: 8px 24px;
  }
  .hint {
    align-items: center;
    min-height: 40px;
    padding: 4px 12px 0 24px;
    gap: 8px;
  }
  .section {
    padding: 16px 24px 4px;
  }
  .dim {
    opacity: 0.5;
  }
  .tick {
    display: flex;
    margin-right: -8px;
  }
</style>
