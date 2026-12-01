// WiseWhisper updater helper. Runs only after the app process terminates.
// No network, no user-data access. Verifies staged PE checksum and rolls back on failure.
package main

import (
 "crypto/sha256"
 "encoding/hex"
 "errors"
 "flag"
 "fmt"
 "io"
 "os"
 "os/exec"
 "path/filepath"
 "strconv"
 "strings"
 "syscall"
 "time"
 "unsafe"
)
func show(title, body string) {
 t,_:=syscall.UTF16PtrFromString(title); b,_:=syscall.UTF16PtrFromString(body)
 user:=syscall.NewLazyDLL("user32.dll"); proc:=user.NewProc("MessageBoxW")
 proc.Call(0,uintptr(unsafe.Pointer(b)),uintptr(unsafe.Pointer(t)),0x10)
}
func fail(err error) { show("WiseWhisper 업데이트 실패",err.Error()+"\n기존 프로그램을 실행하거나 백업 EXE를 확인하세요."); os.Exit(1) }
func hash(path string) (string,error) {f,e:=os.Open(path);if e!=nil{return "",e};defer f.Close();h:=sha256.New();if _,e=io.Copy(h,f);e!=nil{return "",e};return hex.EncodeToString(h.Sum(nil)),nil}
func copyFile(src,dst string) error {in,e:=os.Open(src);if e!=nil{return e};defer in.Close();out,e:=os.OpenFile(dst,os.O_CREATE|os.O_EXCL|os.O_WRONLY,0600);if e!=nil{return e};_,e=io.Copy(out,in);if e==nil{e=out.Sync()};ce:=out.Close();if e==nil{e=ce};if e!=nil{os.Remove(dst)};return e}
func isPE(path string) bool {f,e:=os.Open(path);if e!=nil{return false};defer f.Close();b:=make([]byte,2);n,_:=f.Read(b);return n==2&&string(b)=="MZ"}
func waitForPID(pid int) {
 if pid<=0{return}; kernel:=syscall.NewLazyDLL("kernel32.dll");open:=kernel.NewProc("OpenProcess");wait:=kernel.NewProc("WaitForSingleObject");closeHandle:=kernel.NewProc("CloseHandle")
 handle,_,_:=open.Call(0x00100000,0,uintptr(pid)) // SYNCHRONIZE
 if handle==0{time.Sleep(2*time.Second);return};defer closeHandle.Call(handle)
 wait.Call(handle,60000) // maximum 60 seconds
}
func run() error {
 var pid int;var current,staged,digest string
 flag.IntVar(&pid,"pid",0,"old process id");flag.StringVar(&current,"target","","current application");flag.StringVar(&staged,"staged","","staged new executable");flag.StringVar(&digest,"sha256","","expected SHA-256");flag.Parse()
 if current==""||staged==""||len(digest)!=64{return errors.New("필수 업데이트 정보가 누락되었습니다.")}
 if _,e:=hex.DecodeString(digest);e!=nil{return errors.New("검증값이 올바르지 않습니다.")}
 // Never overwrite helper or any user-data file.
 if strings.ToLower(filepath.Ext(current))!=".exe"||strings.ToLower(filepath.Ext(staged))!=".exe"{return errors.New("EXE 실행파일만 업데이트할 수 있습니다.")}
 targetAbs,e:=filepath.Abs(current);if e!=nil{return e};srcAbs,e:=filepath.Abs(staged);if e!=nil{return e}
 if strings.EqualFold(targetAbs,srcAbs){return errors.New("기존 실행파일과 다운로드 파일이 동일합니다.")}
 waitForPID(pid)
 actual,e:=hash(staged);if e!=nil{return e};if !strings.EqualFold(actual,digest)||!isPE(staged){return errors.New("업데이트 파일 검증에 실패했습니다. 기존 파일을 유지합니다.")}
 temp:=targetAbs+".new-"+strconv.FormatInt(time.Now().UnixNano(),10)+".tmp"
 // tmp must be on the same filesystem to make swap/rollback reliable.
 if e=copyFile(staged,temp);e!=nil{return fmt.Errorf("설치 폴더에 쓰기 실패: %w",e)}
 defer os.Remove(temp)
 actual,e=hash(temp);if e!=nil||!strings.EqualFold(actual,digest){return errors.New("복사된 업데이트 파일 검증 실패")}
 backup:=targetAbs+".previous.exe"
 if _,e=os.Stat(backup);e==nil{backup=targetAbs+".previous-"+time.Now().Format("20060102-150405")+".exe"}
 if e=os.Rename(targetAbs,backup);e!=nil{return fmt.Errorf("기존 EXE를 보호할 수 없습니다: %w",e)}
 if e=os.Rename(temp,targetAbs);e!=nil{_ = os.Rename(backup,targetAbs);return fmt.Errorf("새 EXE 설치에 실패했습니다: %w",e)}
 cmd:=exec.Command(targetAbs);cmd.Dir=filepath.Dir(targetAbs)
 if e=cmd.Start();e!=nil{
   // New application cannot be started; roll back.
   _=os.Rename(targetAbs,targetAbs+".failed.exe")
   _=os.Rename(backup,targetAbs)
   return fmt.Errorf("새 버전을 실행할 수 없어 이전 EXE로 복구했습니다: %w",e)
 }
 _=cmd.Process.Release()
 return nil
}
func main(){if err:=run();err!=nil{fail(err)}}