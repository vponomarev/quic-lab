package ru.vpnc.quiclab

import android.content.Context
import org.json.JSONObject

internal object MdmTelemetryPolicy{
 fun allows(wifiOnly:Boolean,wifi:Boolean,metered:Boolean)=!wifiOnly || wifi
 fun consented(s:MdmState)=s.active && !s.cleanupPending && s.binding!=null && s.rights.telemetry && s.rights.geo
}
internal object MdmTelemetry {
 internal val lock=Any()
 fun setManual(c:Context,enabled:Boolean)=MdmStore(c).setManualTelemetry(enabled)
 @Volatile var status="Сбор выключен"
 private val batch=TelemetryBatch()
 private val uploading=java.util.concurrent.atomic.AtomicBoolean(false)
 @Volatile private var transfer:MdmTransport?=null
 private fun prefs(c:Context)=c.getSharedPreferences("mdm-radio-options",Context.MODE_PRIVATE)
 fun wifiOnly(c:Context)=prefs(c).getBoolean("wifi_only",false)
 fun serverEnabled(c:Context)=prefs(c).getString("server_binding","")==MdmStore(c).read().binding?.id && prefs(c).getBoolean("server_enabled",false)
 fun setWifiOnly(c:Context,value:Boolean)=synchronized(lock){
  check(prefs(c).edit().putBoolean("wifi_only",value).commit())
  transfer?.close()
 }
 fun setServerEnabled(c:Context,value:Boolean){
  prefs(c).edit().putString("server_binding",MdmStore(c).read().binding?.id).putBoolean("server_enabled",value).apply()
 }

 fun reconcile(c:Context,foreground:Boolean=false){
  if(MdmBackground.mode(c)=="quiet"){
   MdmTelemetryService.stop(c)
   if(wanted(c))status="Сбор включён · измерение при тихой синхронизации"
   return
  }
  if(!wanted(c)){if(MdmTelemetryService.running)MdmTelemetryService.stop(c);return}
  if(MdmTelemetryService.running)return
  val allowed=c.checkSelfPermission(android.Manifest.permission.ACCESS_FINE_LOCATION)==android.content.pm.PackageManager.PERMISSION_GRANTED &&
   (foreground || c.checkSelfPermission(android.Manifest.permission.ACCESS_BACKGROUND_LOCATION)==android.content.pm.PackageManager.PERMISSION_GRANTED)
  if(!allowed){status="Сбор включён · откройте приложение или разрешите геопозицию «Всегда»";return}
  runCatching{MdmTelemetryService.start(c)}
   .onFailure{status="Android запретил фоновый запуск · откройте экран телеметрии"}
 }
 fun wanted(c:Context)=MdmTelemetryPolicy.consented(MdmStore(c).read())&&(MdmStore(c).manualTelemetry()||serverEnabled(c))
 fun sampleOnce(c:Context){
  fun granted(p:String)=c.checkSelfPermission(p)==android.content.pm.PackageManager.PERMISSION_GRANTED
  if(!MdmBackground.canSample(wanted(c),granted(android.Manifest.permission.ACCESS_FINE_LOCATION),
    granted(android.Manifest.permission.ACCESS_BACKGROUND_LOCATION),MdmBackground.visible))return
  val generation=MdmStore(c).read().localGeneration
  val sample=MdmRadioSampler(c).sample()
  if(!Thread.currentThread().isInterrupted)append(c,generation,sample)
 }
 fun cancelUpload()=synchronized(lock){transfer?.close()}
 fun stop(c:Context,erase:Boolean){
  synchronized(lock){
   setManual(c,false);transfer?.close();transfer=null
   prefs(c).edit().remove("server_binding").remove("server_enabled").remove("last_upload").remove("reported_dropped").apply()
   if(erase)MdmTelemetryStore(c).erase()
   status="Сбор выключен"
  }
  MdmTelemetryService.stop(c)
 }
 fun rightsChanged(c:Context){
  if(!MdmTelemetryPolicy.consented(MdmStore(c).read()))stop(c,true)
  else synchronized(lock){transfer?.close()}
 }
 fun append(c:Context,generation:Long,sample:JSONObject)=synchronized(lock){
  val state=MdmStore(c).read()
  if(state.localGeneration==generation && wanted(c))MdmTelemetryStore(c).append(sample,System.currentTimeMillis())
 }
 fun upload(c:Context,quiet:Boolean=false,allowed:()->Boolean={true}){
  if(!allowed() || !uploading.compareAndSet(false,true))return
  try{uploadOnce(c,quiet,allowed)}finally{uploading.set(false)}
 }
 private fun uploadOnce(c:Context,quiet:Boolean,allowed:()->Boolean){
  val store=MdmStore(c)
  val state=store.read()
  if(!MdmTelemetryPolicy.consented(state))return
  val queue=MdmTelemetryStore(c);val records=queue.pending(System.currentTimeMillis())
  val dropped=queue.dropped()
  if(records.length()==0 && dropped<=prefs(c).getLong("reported_dropped",0))return
  if(!batch.due(android.os.SystemClock.elapsedRealtime(),quiet))return
  val binding=state.binding!!
  val transport=MdmTransport(c,{store.secret()},wifiOnly={wifiOnly(c)})
  synchronized(lock){
   val latest=store.read()
   if(!allowed() || latest.localGeneration!=state.localGeneration || !MdmTelemetryPolicy.consented(latest)){transport.close();return}
   transfer=transport
  }
  try{
   check(allowed()){"Отправка телеметрии отменена"}
   val body=JSONObject().put("version",1).put("bindingId",binding.id).put("epoch",binding.epoch)
    .put("records",records).put("dropped",dropped)
   val response=JSONObject(transport.post(binding,"telemetry",body.toString()))
   check(response.optBoolean("accepted"))
   synchronized(lock){
    val latest=store.read()
    if(latest.localGeneration==state.localGeneration && MdmTelemetryPolicy.consented(latest)){
     queue.acknowledge((0 until records.length()).map{records.getJSONObject(it).getString("id")}.toSet(),System.currentTimeMillis())
     prefs(c).edit().putLong("last_upload",System.currentTimeMillis()).putLong("reported_dropped",dropped).apply()
     status="Отправлено измерений: "+records.length()
    }
   }
  }finally{synchronized(lock){if(transfer===transport)transfer=null};transport.close()}
 }
 fun lastUpload(c:Context)=prefs(c).getLong("last_upload",0)
}
