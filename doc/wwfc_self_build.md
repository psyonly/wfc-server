## WWFC私有搭建

### 背景
1. Nindento WFC官方渠道已经关闭
2. 第三方私有服务器不稳定，多在国外，延迟较大
3. **受限于NAT类型，多数服务器极不稳定，NATNEG功能受限**
4. 第三方私有服务不安全

### 目标
1. 基于开源项目wfc-server（即外网WiiLink私服的源代码）搭建私有的Self-Nintendo-WFC
2. 提供两种组网方式：物理局域网/异地虚拟组网

### 准备
1. Github wfc-server项目 `github.com/WiiLink24/wfc-server`
2. 一台服务器，最好是linux系统，用于安装涉及到的所有服务
3. Github NintendoCerts项目 `github.com/larsenv/NintendoCerts`
4. 自建DNS服务器程序 **dnsmasq/coreDNS/AdGuardHome** 支持DNS重写即可
5. postgresql数据库
6. openssl
7. tailscale
8. 有一定的编程能力，懂linux命令，能进行常见服务的部署，有一定解决问题的能力
9. 两台及以上支持NDS的设备（实机/melonds模拟器）

### 搭建过程

#### 1. postgresql数据库安装

在服务器上安装postgresql数据库，版本不要太低，win/linux均可，推荐linux会稳定一些。

#### 2. DNS服务安装

根据个人喜好来决定，如果你的服务器已经有现成的DNS服务器，可以直接复用，这里由于我已经有了AdGuardHome，正好可以利用他的DNS rewrites特性。  
只需要打开AGH的web页面，在Filters-DNSrewrites里面添加一条`*.nintendowifi.net <wfc服务所在主机IP>`即可

#### 3. wfc-server编译部署

可以访问源码仓库：[github.com/WiiLink24/wfc-server](github.com/WiiLink24/wfc-server)，由于并没有release，所以只能自行下载源码编译了，编译也不复杂，按照README中的步骤即可。  
编译完成`wwfc`后，还需要将原先的`config_example.xml`复制为`config.xml`，并将相关配置修改为所需要的值。配置文件样例中，有所有字段的注释，按照提示修改就可以了。  
最后在运行之前，还需要将`schema.sql`在数据库实例中执行一遍，确保相关的表结构都完整，需要注意的是还需要手动创建数据库、role等，这些都跟配置文件中的内容相关，需要根据你的实例来调整。  

#### 4. 局域网调试

执行命令`./wwfc`，如果配置都没有问题的话，程序应该就可以跑起来了，会有如下打印：  
```shell
2026/12/02 17:28:11 N[FRONTEND]: Listening on 0.0.0.0:29998
2026/12/02 17:28:11 I[FRONTEND]: Running fROM /mnt/wwfc/wwfc.exe
2026/12/02 17:28:11 N[FRONTEND]: Listening on 0.0.0.0:29900 for gpcm
2026/12/02 17:28:11 N[FRONTEND]: Listening on 0.0.0.0:29920 for gamestats
2026/12/02 17:28:11 N[FRONTEND]: Listening on 0.0.0.0:28910 for serverbrowser
2026/12/02 17:28:11 N[FRONTEND]: Listening on 0.0.0.0:29901 for gpsp
2026/12/02 17:28:11 I[NAS]: the file './profanity.txt' is empty
2026/12/02 17:28:11 N[NATNEG]: Listening on 0.0.0.0:27901
2026/12/02 17:28:11 N[NAS]: Starting HTTP server on 0.0.0.0:80
2026/12/02 17:28:11 N[QR2]: Listening on 0.0.0.0:27900
2026/12/02 17:28:12 N[BACKEND]: Listening on 0.0.0.0:29999
2026/12/02 17:28:12 N[FRONTEND]: Connected to backend
```
可以看到最后一行`N[FRONTEND]: Connected to backend`并且没有多余的报错时，时就证明服务已经正常跑起来了。如果不放心，可以访问下[http://nas.nintendowifi.net/nastest.jsp](http://nas.nintendowifi.net/nastest.jsp)这个URI，如果能正常展示`AuthServer is up`，那就说明服务是正常的，这也是程序中写好的用于测试的一个URI。  
但是由于默认是运行在80端口的http服务，而普通NDS的ROM默认是会以https协议去访问*.nintendowifi这些域名的，所以到此为止，游戏还是无法接入到wfc服务器的，此时需要使用打过补丁的ROM，才能正常连接到wfc服务。如果下载不到打过补丁的ROM，可以直接去[https://github.com/AdmiralCurtiss/WfcPatcher](https://github.com/AdmiralCurtiss/WfcPatcher)这个仓库下载一个补丁工具，自行生成补丁。  
待补丁打好后，重新进入游戏，在WIFI设置中，修改DNS为运行了本地DNS服务的那个服务器的IP，即可连接到wfc服务了。

#### 5. 不用打补丁的方法

如果你用的是NDS实际或者觉得打补丁太麻烦了，那么可以考虑下面这一种方法，给wfc服务加上TLS证书。  

##### 原理

官方的wfc服务是运行在公网上的，入口处的web服务也是有Nintendo签名证书的，原版的ROM中的代码也是以https前缀来访问的，那么我们可以给自己的wfc加上Nintendo签名证书吗？这确实是可行的，早在多年之前，就有人通过Wii解包的方式获得了Nintendo域名的签名证书，可以访问[github.com/larsenv/NintendoCerts](github.com/larsenv/NintendoCerts)来获取到这些资源，并且通过openssl将证书转换成wwfc服务所需要的格式，这里就不给出操作步骤了。 

##### 配置修改
最终所用到的证书文件在配置文件中对应这几项：  
```xml
    <!-- Path to the certificate and key used for modern web browser requests -->
    <certPath>fullchain.pem</certPath>
    <keyPath>privkey.pem</keyPath>

    <!-- Path to the certificate, Wii client certificate and key used for the DS DNS exploit -->
    <certDerPathDS>nas-cert.der</certDerPathDS>
    <wiiCertDerPathDS>nwc.der</wiiCertDerPathDS>
    <keyPathDS>nas-key.pem</keyPathDS>
```
同时还需要把`enableHttps`设置为true，才可以启用https。由于http和https这两项不冲突，所以可以同时保持开启状态，支持原版ROM和补丁后的ROM。  
此时再运行原版ROM，连接WFC服务时就不会再报出错误码了。  

#### 6. 异地组网

后面再来补充这块内容吧。