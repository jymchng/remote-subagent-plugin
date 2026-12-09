// Not Go, no runtime, no GC: spin on CLOCK_MONOTONIC and record every gap > 1 ms.
// If gaps of ~70 ms appear here, the stall is the host/hypervisor/scheduler, not our code.
#include <stdio.h>
#include <time.h>
#include <stdlib.h>
static double now(void){struct timespec t;clock_gettime(CLOCK_MONOTONIC,&t);return t.tv_sec*1e3+t.tv_nsec/1e6;}
int main(int argc,char**argv){
  double secs = argc>1?atof(argv[1]):10, start=now(), last=start, t;
  int gaps=0; double worst=0; double sum=0;
  while((t=now())-start<secs){
    double g=t-last; last=t;
    if(g>1.0){gaps++;sum+=g;if(g>worst)worst=g; if(gaps<=12)printf("  gap %.1f ms at +%.2fs\n",g,(t-start)/1e3);}
  }
  printf("gaps>1ms: %d, worst %.1f ms, total stalled %.0f ms of %.0f ms (%.2f%%)\n",gaps,worst,sum,secs*1e3,100*sum/(secs*1e3));
  return 0;}
