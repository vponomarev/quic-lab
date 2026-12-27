package ru.vpnc.quiclab

import android.app.*
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.os.IBinder
import java.util.concurrent.atomic.AtomicBoolean

/** Explicit location FGS keeps radio reads legal while the screen is off. */
class MdmTelemetryService:Service(){
 private val ending=AtomicBoolean(false)
 private var worker:Thread?=null
 private var monitor:MdmSleepMonitor?=null
 override fun onBind(intent:Intent?):IBinder?=null
 override fun onStartCommand(intent:Intent?,flags:Int,startId:Int):Int{
  if(intent?.action=="stop"){
   MdmTelemetry.setManual(this,false)
   // Explicit legacy stop also revokes consent, even if the server requests collection.
   runCatching{
    val controller=MdmRuntime.controller(this)
    controller.setRights(controller.read().rights.copy(geo=false))
   }
   MdmTelemetry.stop(this,true);stopSelf();return START_NOT_STICKY
  }
  if(!MdmTelemetry.wanted(this) || MdmBackground.mode(this)!="continuous"){stopSelf();return START_NOT_STICKY}
  if(worker!=null)return START_STICKY
  val sleep=try{
   AppServiceNotification.start(this,"geo",ServiceInfo.FOREGROUND_SERVICE_TYPE_LOCATION)
   MdmSleepMonitor(this)
  }catch(_:Exception){
   MdmTelemetry.status="Android не разрешил сбор: откройте экран телеметрии и проверьте разрешение геопозиции"
   stopSelf();return START_NOT_STICKY
  }
  monitor=sleep
  running=true
  worker=Thread({
   while(!ending.get()){
    try{
     sleep.awaitSample()
     if(ending.get())break
     if(!MdmTelemetry.wanted(this) || MdmBackground.mode(this)!="continuous"){stopSelf();break}
     val generation=MdmStore(this).read().localGeneration
     MdmTelemetry.status="Сбор данных Wi-Fi и сот"
     val sample=MdmRadioSampler(this).sample()
     MdmTelemetry.append(this,generation,sample)
     try{MdmTelemetry.upload(this,allowed={ !ending.get() && !sleep.sleeping() })}
     catch(_:Exception){MdmTelemetry.status=if(MdmTelemetry.wifiOnly(this))"Данные сохранены · ожидание Wi-Fi/сервера" else "Данные сохранены · ожидание связи с сервером"}
    }catch(_:InterruptedException){break}
     catch(_:Exception){MdmTelemetry.status="Ошибка сбора телеметрии"}
    if(ending.get())break
    try{sleep.pause(30000)}catch(_:InterruptedException){break}
   }
  },"mdm-radio").also{it.start()}
  return START_STICKY
 }
 override fun onDestroy(){ending.set(true);worker?.interrupt();monitor?.close();monitor=null;MdmTelemetry.cancelUpload();running=false;AppServiceNotification.stop(this);super.onDestroy()}
 companion object{
  @Volatile var running=false
  fun start(c:Context){c.startForegroundService(Intent(c,MdmTelemetryService::class.java))}
  fun stop(c:Context){c.stopService(Intent(c,MdmTelemetryService::class.java))}
 }
}
