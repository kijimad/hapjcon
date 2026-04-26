```
sudo tee /etc/modprobe.d/blacklist-nintendo.conf <<< "blacklist hid_nintendo"
sudo modprobe -r hid_nintendo
```
