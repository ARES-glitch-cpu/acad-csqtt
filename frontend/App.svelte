<script lang="ts">
 import {onMount} from 'svelte';
 import TitleBar from './components/TitleBar.svelte';
 import Icon from './components/Icon.svelte';
 import Fields from './components/Fields.svelte';
 import UpdateDialog from './components/UpdateDialog.svelte';
 import logo from '../assets/icons/CS_logo.png';
 import {backend} from './api';
 import {defaults,type Profile,type State,type Update} from './types';
 import {version} from './package.json';

 let profile:Profile={...defaults};
 let remember=true;
 let page='connection';
 let loading=true;
 let action=false;
 let error='';
 let saveMessage='';
 let state:State={status:'offline',message:'Готов к подключению',active:0,upload:0,download:0,uploadKbps:0,downloadKbps:0,streamsActive:0,streamsLimit:0,streamsCeiling:0,streamsWaiting:0,ip:'',ready:false,logs:[],revision:0,update:null,updateChecking:false,updateMessage:''};
 let modal:Update|null=null;
 let dismissed='';
 
 let saveTimer:ReturnType<typeof setTimeout>;
 let saveRevision=0;
 let saveChain=Promise.resolve();
 let logBox:HTMLDivElement;

 $: online=state.status==='online';
 $: running=state.status!=='offline';
 $: stopping=state.status==='stopping';
 $: connecting=['connecting','checking','recovering'].includes(state.status);
 $: statusTitle=({offline:'Отключено',connecting:'Подключение',checking:'Проверка интернета',online:'Подключено',recovering:'Восстановление',stopping:'Отключение',unconfirmed:'Нужна проверка'} as Record<string,string>)[state.status]||state.status;
 $: if(state.update&&state.update.version!==dismissed)modal=state.update;

 const mb=(value:number)=>(value/1048576).toLocaleString('ru-RU',{maximumFractionDigits:2,minimumFractionDigits:2});
 const kbps=(value:number)=>value.toLocaleString('ru-RU',{maximumFractionDigits:1});
 function accept(next:State){
  state=next;
  if(page==='logs'&&logBox&&logBox.scrollHeight-logBox.scrollTop-logBox.clientHeight<70)
   requestAnimationFrame(()=>logBox.scrollTop=logBox.scrollHeight);
 }
 onMount(()=>{
  let disposed=false;
  let unsubscribe:undefined|(()=>void);
  void backend().Initial().then(data=>{
   if(disposed)return;
   profile={...defaults,...data.profile,provider:'mtslink',transport:'vp8channel',tun:data.profile.tun||'0'};
   accept(data.state);
   error=data.error;
   loading=false;
   unsubscribe=window.runtime?.EventsOn('state',accept);
  }).catch(e=>{error=String(e);loading=false;});
  const unload=()=>{clearTimeout(saveTimer);if(saveRevision)void flush();};
  window.addEventListener('beforeunload',unload);
  return()=>{disposed=true;unsubscribe?.();clearTimeout(saveTimer);window.removeEventListener('beforeunload',unload);};
 });
 function dirty(){
  profile.provider='mtslink';
  profile.transport='vp8channel';
  saveRevision++;
  saveMessage='Сохранение…';
  void backend().SetDraft({...profile},remember).catch(e=>error=String(e));
  clearTimeout(saveTimer);
  saveTimer=setTimeout(()=>void flush().catch(e=>error=String(e)),400);
 }
 async function flush(){
  clearTimeout(saveTimer);
  const revision=saveRevision;
  const value={...profile};
  const enabled=remember;
  saveChain=saveChain.catch(()=>{}).then(()=>backend().SaveProfile(value,enabled));
  try{
   await saveChain;
   if(saveRevision===revision){saveRevision=0;saveMessage=enabled?'Настройки сохранены':'Сохранение выключено';}
  }catch(e){saveMessage='Не удалось сохранить';throw e;}
 }
 async function toggle(){
  if(action||stopping)return;
  action=true;
  error='';
  try{
   let next:State;
   if(running)next=await backend().Disconnect();
   else{await flush();next=await backend().Connect();}
   if(next.revision>=state.revision)accept(next);
  }catch(e){error=String(e);if(!running)page='settings';}
  finally{action=false;}
 }
 async function mode(value:string){
  if(profile.tun==='1')return;
  profile.system_proxy=value;
  dirty();
  try{await flush();await backend().SetSystemProxy(value==='1');}
  catch(e){error=String(e);}
 }
 function setTun(enabled:boolean){
  if(running)return;
  profile.tun=enabled?'1':'0';
  if(enabled)profile.system_proxy='0';
  dirty();
 }
 async function checkUpdates(){
  state={...state,updateChecking:true};
  await flush();
  await backend().CheckUpdates();
 }
 async function openUpdate(){
  try{await backend().OpenUpdate();dismissed=modal?.version||'';modal=null;}
  catch(e){error=String(e);}
 }
 function later(){dismissed=modal?.version||state.update?.version||'';modal=null;}
 async function copyLogs(){
  try{await navigator.clipboard.writeText(state.logs.map(l=>l.time+' '+l.message).join('\n'));}
  catch{error='Не удалось скопировать журнал. Используйте экспорт.';}
 }
 async function hide(){
  try{await flush();await backend().HideToTray();}
  catch(e){error=String(e);}
 }
</script>

<TitleBar connected={online} {loading} onWindowError={message=>error=message}/>
<div class="app-shell">
 <nav class="sidebar" aria-label="Основная навигация">
  <img class="rail-logo" src={logo} alt="CSQTT"/>
  <div class="rail-divider"></div>
  {#each [{id:'connection',name:'Подключение',icon:'monitor'},{id:'settings',name:'Настройки',icon:'settings'},{id:'logs',name:'Журнал',icon:'logs'}] as item}
   <button class:active={page===item.id} class="nav-item" aria-label={item.name} aria-current={page===item.id?'page':undefined} on:click={()=>page=item.id}>
    <Icon name={item.icon} size={23}/><span class="nav-tooltip">{item.name}</span>
   </button>
  {/each}
  <div class="side-spacer"></div><span class="rail-version">v{version}</span><span class="rail-status" class:online></span>
 </nav>
 <main>
  <header class="page-header">
   <div><h1>{page==='connection'?'МТС Линк':page==='settings'?'Настройки':'Журнал'}</h1><p>{page==='connection'?'Зашифрованное подключение через olcRTC и MTS Link.':page==='settings'?'Профиль MTS Link, транспорт и параметры сети.':'События подключения и диагностика.'}</p></div>
   <span class="status-badge" class:online class:connecting><i></i>{statusTitle}</span>
  </header>
  {#if error}<div class="notice error" role="alert"><Icon name="alert"/>{error}<button aria-label="Закрыть сообщение" on:click={()=>error=''}><Icon name="x"/></button></div>{/if}
  <div class="page connection-page" hidden={page!=='connection'} inert={page!=='connection'}>
   <section class="stats" aria-label="Статистика подключения">
    {#each [{name:'Активные потоки',value:String(state.active),unit:'',icon:'server'},{name:'Отправлено',value:mb(state.upload),unit:'МБ',icon:'globe'},{name:'Получено',value:mb(state.download),unit:'МБ',icon:'download'}] as metric}
     <div class="stat"><div><span>{metric.name}</span><Icon name={metric.icon}/></div><strong>{metric.value}<small>{metric.unit}</small></strong></div>
    {/each}
   </section>
   <div class="connection-grid">
    <section class="card connection-card" class:online class:connecting>
     <div class="card-heading"><span>МТС Линк</span><span class="tiny">VP8Channel × {profile.vp8_channels} · olcRTC</span></div>
     <div class="power-area">
      <button class="power-button" class:online class:connecting class:stopping disabled={loading||action||stopping} on:click={toggle} aria-label={stopping?'Отключение':running?'Отключить':'Подключить'}>
       <span class="power-ring"></span><span class="power-face"><Icon name="power" size={49}/><strong>{stopping?'Отключение…':running?'Отключить':'Подключить'}</strong></span>
      </button>
      <h2>{statusTitle}</h2><p aria-live="polite">{state.message}</p>
     </div>
     <div class="mode-row">
      <div>
       <label class="check"><input type="checkbox" checked={profile.system_proxy==='1'} disabled={!state.ready||profile.tun==='1'} on:change={e=>void mode(e.currentTarget.checked?'1':'0')}/><span>Системный прокси Windows</span></label>
       <small class="muted">{profile.tun==='1'?'Отключён: системный TUN перехватывает весь трафик.':state.ready?'HTTP/HTTPS Windows через 127.0.0.1:'+profile.http_port:'Доступен после запуска локального прокси.'}</small>
      </div>
      <div>
       <label class="check"><input type="checkbox" checked={profile.tun==='1'} disabled={running} on:change={e=>setTun(e.currentTarget.checked)}/><span>TUN — весь компьютер</span></label>
       <small class="muted">{profile.tun==='1'?'Весь IPv4/IPv6-трафик Windows через MTS Link. Нужен запуск от имени администратора.':'Выберите до подключения; нужен корпоративный HTTP-прокси и ICE TCP.'}</small>
      </div>
     </div>
     <div class="corporate-row">
      <div><strong>Транспорт</strong><span>VP8Channel × {profile.vp8_channels} · ICE {profile.ice_mode.toUpperCase()} · UDP relay {profile.udp_relay==='1'?'включён':'выключен'}</span></div>
      <span class="tiny">MTS Link</span>
     </div>
    </section>
    <aside class="card session-card">
     <div class="section-heading"><Icon name="shield"/><h2>Соединение</h2></div>
     <p class="muted">Локальные прокси для приложений Windows</p>
     <dl>
      <div><dt>Внешний IP</dt><dd class:online>{state.ip||'—'}</dd></div>
      <div><dt>Транспорт</dt><dd>VP8Channel × {profile.vp8_channels}</dd></div>
      <div><dt>ICE</dt><dd>{profile.ice_mode.toUpperCase()}</dd></div>
      <div><dt>Шифрование</dt><dd>olcRTC · OLC2</dd></div>
     </dl>
     <div class="local-endpoints">
      <div><span>SOCKS5</span><code>127.0.0.1:{profile.socks_port}</code></div>
      <div><span>HTTP</span><code>127.0.0.1:{profile.http_port}</code></div>
     </div>
     <div class="local-endpoints">
      <div><span>Отдача сейчас</span><code>{kbps(state.uploadKbps)} кбит/с</code></div>
      <div><span>Загрузка сейчас</span><code>{kbps(state.downloadKbps)} кбит/с</code></div>
     </div>
     {#if state.streamsLimit>0}
      <div class="local-endpoints">
       <div><span>TCP-потоки</span><code>{state.streamsActive}/{state.streamsLimit} · max {state.streamsCeiling}</code></div>
       <div><span>В очереди</span><code>{state.streamsWaiting}</code></div>
      </div>
     {/if}
     <button class="btn full" disabled={!state.ready||state.status==='checking'} on:click={()=>void backend().CheckInternet()}><Icon name="refresh" size={16}/>Проверить интернет</button>
     <button class="text-button" on:click={()=>page='settings'}>Настройки подключения<Icon name="arrow" size={14}/></button>
     <p class="session-note">{profile.tun==='1'?'Встроенный TUN направляет системный трафик через локальный SOCKS5 MTS Link. Корпоративный прокси olcRTC закреплён вне TUN.':'Системный прокси направляет HTTP/HTTPS-приложения Windows через локальный HTTP-прокси.'}</p>
    </aside>
   </div>
  </div>
  <div class="page settings-page" hidden={page!=='settings'} inert={page!=='settings'}>
   <div class="settings-grid">
    <section class="card settings-card">
     <h2>Профиль MTS Link</h2><p>Вставьте полную ссылку профиля olcRTC с адресом комнаты и ключом.</p>
     <Fields disabled={running} bind:profile changed={dirty} fields={[{key:'mts_profile',label:'Профиль olcRTC',secret:true,hint:'Вставьте olcrtc://mtslink?...; ключ хранится в локальном profile.json.'}]}/>
    </section>
    <section class="card settings-card">
     <h2>Транспорт и ICE</h2><p>FPS задаёт частоту публикации, а общий Batch делится между независимыми каналами: четыре канала не должны создавать четыре независимых максимальных всплеска.</p>
     <label class="field"><span>Транспорт</span><input value="VP8Channel" disabled/></label>
     <Fields disabled={running} bind:profile changed={dirty} fields={[
      {key:'fps',label:'FPS (1–120)'},
      {key:'batch_size',label:'Общий Batch (1–4096)',hint:'Общий бюджет пакетов делится между каналами. Например, Batch 64 при четырёх каналах даёт примерно 16 пакетов на канал.'},
      {key:'vp8_channels',label:'Независимые VP8Channel (1–4)',options:['1','2','3','4'],hint:'Каждый канал — отдельная сессия MTS Link, WebRTC PeerConnection и KCP. Новые TCP-потоки распределяются по наименее загруженному доступному каналу; при сбоях канал временно исключается.'},
      {key:'max_streams',label:'Верхний предел TCP-потоков (1–2048)',hint:'Это потолок для автоматического ограничителя. В профиле stable приложение начинает с 6 и обычно не поднимается выше 12; при плохих соединениях лимит снижается.'},
      {key:'network_profile',label:'Профиль управления нагрузкой',options:['stable','balanced','performance'],hint:'stable — осторожный допуск потоков для слабой отдачи; balanced — больше параллелизма; performance — быстрее на хорошей сети, но выше риск перегрузки.'},
      {key:'ice_mode',label:'ICE-режим (AUTO / TCP / UDP / BOTH)',options:['auto','tcp','udp','both'],hint:'AUTO: без внешнего прокси предлагает UDP+TCP и позволяет ICE выбрать рабочий маршрут; с корпоративным HTTP CONNECT или TUN автоматически использует только TCP. UDP через обычный HTTP CONNECT не проходит.'}
     ]}/>
    </section>
    <section class="card settings-card">
     <h2>Сетевые параметры</h2><p>DNS используется клиентом olcRTC для разрешения адресов через исходную сеть.</p>
     <Fields disabled={running} bind:profile changed={dirty} fields={[
      {key:'dns',label:'DNS IPv4',hint:'Можно указать несколько адресов через запятую. Пустое поле — 8.8.8.8:53.'},
      {key:'udp_relay',label:'UDP relay',options:['1','0']}
     ]}/>
    </section>
    <section class="card settings-card">
     <h2>Внешний HTTP/HTTPS-прокси</h2><p>Прокси используется для API, HTTP-сигнализации и ICE-TCP через HTTP CONNECT к SFU. Для корпоративной сети выберите ICE TCP. UDP через обычный HTTP-прокси не передаётся.</p>
     <Fields disabled={running} bind:profile changed={dirty} fields={[
      {key:'internet_mode',label:'Использовать внешний прокси',options:['direct','proxy']},
      {key:'proxy_scheme',label:'Тип прокси',options:['http','https']},
      {key:'proxy',label:'IP или домен и порт',hint:'Например 192.0.2.10:8080'},
      {key:'proxy_user',label:'Логин'},
      {key:'proxy_password',label:'Пароль',secret:true}
     ]}/>
     <p class="feedback">{#if profile.internet_mode==='proxy'}{#if profile.ice_mode==='tcp' || profile.ice_mode==='auto'}Корпоративный прокси включён: ICE TCP идёт через HTTP CONNECT (для AUTO TCP выбирается автоматически). При отказе CONNECT прямое подключение не используется.{:else}Для корпоративного HTTP/HTTPS-прокси выберите ICE TCP. UDP и режим TCP + UDP отключены для предотвращения обхода прокси.{/if}{:else}Режим direct — подключение без внешнего прокси. AUTO предлагает UDP и TCP; ICE выбирает рабочую пару. Учётные данные сохраняются в локальном profile.json.{/if}</p>
    </section>
    <section class="card settings-card">
     <h2>Локальные прокси</h2><p>Эти адреса слушают только 127.0.0.1.</p>
     <Fields disabled={running} bind:profile changed={dirty} fields={[
      {key:'socks_port',label:'Локальный SOCKS5'},
      {key:'http_port',label:'Локальный HTTP'}
     ]}/>
    </section>
    <section class="card settings-card">
     <h2>Сохранение настроек</h2>
     <label class="check"><input type="checkbox" bind:checked={remember} on:change={dirty}/><span>Сохранять профиль рядом с программой</span></label>
     <p>Профиль хранится в profile.json. Для защиты ключа не передавайте этот файл другим людям и не добавляйте его в архивы.</p>
     <span class="save-status" role="status">{saveMessage||'Изменения сохраняются автоматически'}</span>
    </section>
    <section class="card settings-card">
     <h2>Обновления</h2><p>Установлена версия v{version}</p>
     <button class="btn" disabled={state.updateChecking} on:click={()=>void checkUpdates().catch(e=>error=String(e))}><Icon name="refresh" size={16}/>{state.updateChecking?'Проверяю…':'Проверить обновления'}</button>
     <p class="feedback">{state.updateMessage}</p>
     {#if state.update}<button class="text-button" on:click={()=>modal=state.update}>Посмотреть обновление<Icon name="arrow" size={14}/></button>{/if}
    </section>
   </div>
  </div>
  <div class="page logs-page" hidden={page!=='logs'} inert={page!=='logs'}>
   <div class="logs-toolbar"><span>{state.logs.length} событий · ключи и пароли скрыты</span><div><button class="btn" on:click={copyLogs}><Icon name="copy" size={16}/>Копировать</button><button class="btn" on:click={()=>void backend().ExportLog().catch(e=>error=String(e))}><Icon name="download" size={16}/>Сохранить</button></div></div>
   <div class="card log-box" bind:this={logBox} role="textbox" aria-readonly="true" aria-multiline="true" tabindex="0" aria-label="Журнал событий">
    {#if page==='logs'}
     {#each state.logs as line}<div class="log-line" class:error-line={line.level==='error'}><time>{line.time}</time><span>{line.message}</span></div>{:else}
      <div class="empty"><Icon name="logs" size={35}/><h2>Журнал пока пуст</h2><p>Здесь появятся события после подключения.</p></div>
     {/each}
    {/if}
   </div>
  </div>
  <footer><span><Icon name="shield" size={14}/>MTS Link · olcRTC · настройки остаются на вашем компьютере</span><button class="text-button" on:click={hide}>Свернуть в трей<Icon name="arrow" size={13}/></button></footer>
 </main>
</div>
<UpdateDialog update={modal} current={version} {later} open={()=>void openUpdate()}/>
